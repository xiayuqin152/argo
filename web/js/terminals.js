import { isImage } from './images-model.js';
import { beginNavigation } from './navigation.js';
import { hasRunTasks } from './bgtasks.js';
import { CODEX_RULES_NOTE, codexRulesPrompt } from './agent-kit-model.js';
import { hoverImage, leaveImage } from './images.js';
import { openLocalPath, pathRoutes } from './file-links.js';
import { writeClipboard } from './clipboard.js';
import { openPathMenu, hoverPath, leavePath } from './path-menu.js';
import { terminalCommitLinks, findCommitTokens, probeCommits, openCommitMenu, commitHint, MAX_COMMITS } from './commit-links.js';
import { answerable, answerMenuItems, openAnswer, copyAnswer } from './agent-answer.js';
// Terminal area of the current context (docs/api.md v1.3/v1.5): herdr-style
// tabs (＋ at the end) where each tab is an arbitrary split tree of panes.
// Panes are typed ("terminal" now; "browser" is reserved for v1.6) and each
// has a 30px header with the agent icon, name and directory. Terminals live in
// loomd; panes attach over /api/terminals/{id}/io (v1.10 ack flow control,
// snapshot, gap: termflow.js), reconnect with backoff and resume where they
// were. Every context keeps its own tabs. Hidden terminals keep receiving
// output; xterm instances are kept across workspaces up to an LRU budget
// (termpool.js, default 40) and only the evicted ones are released.
import { Terminal } from '/vendor/xterm/xterm.mjs';
import { OverlayScrollbarFitAddon } from './term-fit.js';
import { Unicode11Addon } from '/vendor/xterm/addon-unicode11.mjs';
import { SearchAddon } from './termsrch-addon.js';
import { h, icon, $$, bus, isMac, basename, within, cliLogo, cliLabel, scrollIntoStrip, debounce, soon, store, stamp, patchChildren, morph, timeTag } from './util.js';
import { groupProfiles, lastCLI, rememberCLI, sourceLabel, profileSubtitle, profileTitle, cliLoad, checkoutNote, sameCheckoutText, levelBlocked, PERM_NOTE, PERM_NOTE_KEY, showPermNote } from './clis.js';
import { AUTONOMY, levelOf } from './autonomy.js';
import { stampName, taskRepos } from './taskrules.js';
import { taskBrief, briefPrompt } from './taskflow-model.js';
import { canSwitchGroup } from './profile-switch-model.js';
import { sessionStart } from './session-start.js';
import { cachedProfiles, refreshProfiles } from './profiles-cache.js';
import { closePaneText, closeTabText, closeNeedsConfirm, queueNote } from './close-text.js';
import { earlyEnd, endReason } from './end-reason-model.js';
import { api, apiFor, LiveSocket, ApiError, REQUEST_TIMEOUT_MS, terminalIoPath } from './api.js';
import { activeHostID, clientFor, hostDirectory, HostScopedMap, HostScopedSet, resourceKey, sameHostID } from './host-client.js';
import { activeSlot, storageSlot } from './host-storage.js';
import { CHAT_WIDTHS, CHAT_SIZES } from './appearance-model.js';
import { app, saveUi, saveUiNow, ctxUi, saveSettings, focusRef, stillFocused, hostFocused } from './state.js';
import { deferRender } from './press.js';
import { webSearchHint } from './websearch-model.js';
import { PASTE_IMAGE_TYPES, pasteImageHint } from './delivery-model.js';
import { moveTo, dockTree, movePane } from './tabdrag-model.js';
import { installTile, confirmTileClose, isTileTab, untileTab, tileJoinButton, paintTileJoin, tileTabMenuItem } from './tile.js';
import { trackPointer } from './pointer-drag.js';
import { sameLogicalFocusTarget } from './focus.js';
import { count, termStat, forgetTerm } from './perf.js';
import { terminalFocus } from './terminal-focus.js';
import { switchTimings } from './terminal-switch-timing.js';
import { validTerminalList, sanitizeFloatingTerminal } from './layout-model.js';
import { FloatingTerminal } from './floating-terminal.js';
import { holdList, revisitList } from './revisit-model.js';
import { paneHeadState, permissionMark, paneStateChip } from './panehead-model.js';
import { createPaneCloseButton, PANE_CLOSE_SEL, paneCloseVisible, paneCloseTitle } from './pane-close.js';
import { gitOpBadge } from './git-op.js';
import { opText } from './git-op-model.js';
import { contextMenu, confirmDialog, promptDialog, toast, closeMenu, noProjectState, modal, toastError, ctxMeter, paintCtxMeter, dialogOpen, menuOpen, registerDialog } from './ui.js';
import { statusText, statusShape } from './status-words.js';
import { errorLine } from './error-model.js';
import { failureContext } from './failure-diagnostics-model.js';
import { splitEven, removeEven, equalizeAll } from './split-model.js';
import { liveZoom, toggledZoom, paneZoomTitle, paneZoomHint, escRestoresZoom, ESC_OWNERS, HEAD_SKIP, ZOOM_HEADS, NOT_SPLIT as ZOOM_NOT_SPLIT } from './pane-zoom-model.js';
import { recordClosed, recordKey, placementOf, reinsert, normalizeClosed, raceOfRun, groupClosed, rebuildTree, tidyRow, newClosedId, slotIndex, BATCH_WHY, reopenIndex } from './termclosed-model.js';
import { exportSnapshot, exportFilename, MAX_EXPORT_LINES, prevOutputTail, bufferCut, cutNote, withCutNote } from './termexport-model.js';
import { shortCwd } from './sessions-model.js';
import { unmanagedTitle, agentRows, agentNameTags, agentDisplayStatus, agentDisplayText, unmanagedDisplayStatus } from './sidebar-model.js';
import { leadBadge } from './lead-badge-model.js';
import { startClock } from './name-tags.js';
import { whenText, fullText } from './time-text.js';
import { remoteMark, remoteSignature } from './remote-mark.js';
import { sshDrop, stillDropped, reconnectInput, dropText, latestCommand } from './ssh-drop-model.js';
import { stripPasteMarkers, pasteDecision, pasteGuard, pasteLarge, pasteMatchesSelection, referenceFor, pickTarget, findPathTokens, findUrls, resolveTermPath } from './linkage.js';
import { handleTerminalLink, isHttpUrl, terminalLinkHint, isLoopbackUrl, remoteLinkHint, remotePathHint } from './link-actions.js';
import { optionForcesSelection, selectDragHint } from './term-select.js';
import { openTabSearch, tabSearchOpen, closeTabSearch } from './tabsearch.js';
import { inNativeShell, terminalSignal, writeClipboardText, clipboardImage, canAskClipboardImage } from './bridge.js';
import { parseOsc52, osc52Accepted, isControlV, InputHold, clipboardImageFile, pastedImages, tooManyImagesText, unsupportedImagesText } from './clip-model.js';
import { terminalSignalMessage, commandDoneMessage, answersProgramStatus, PROGRAM_STATUS_REPLY, osc7Dir } from './termsignal-model.js';
import { contextOf, contextRoots, launchRoot, contextExists, contextLabel, focusPaths } from './contexts.js';
import { hasCap, CAP } from './caps.js';
import { TermFlow } from './termflow.js';
import { TermBatch } from './termbatch.js';
import { TermPool, termPoolMax, pressureBudget, webglPressureBudget } from './termpool.js';
import { nextBackground } from './termconnect-model.js';
import { uiStatus, attention, isUnread, stateLabel } from './agentstate.js';
import { markAgentSeen, markTerminalSeen } from './agent-seen.js';
import { formatCompactTokens } from './usage.js';
import { usageHead, usageMetrics, usageTooltip, consumptionRows, cacheChip, cacheExpiryNote } from './usage.js';
import { handedText } from './fork-model.js';
import { linkUnknown, linkExhausted, linkDetail, newAttemptID } from './link.js';
import { LinkNoticeGate, linkNotice, resyncNotice, RESYNC_NOTICE_MS } from './link-notice.js';
import { WORD_SEPARATOR, cjkWordAt, tidyAgentCopy } from './termselect.js';
import { manualReconnect } from './reconnect.js';
import { frameBatcher, joinBytes, splitInput, orderedInput, INPUT_CHUNK, INPUT_HTTP_TIMEOUT_MS, INPUT_MAX } from './inputbatch.js';
import { fmtBytes } from './drop-format.js';
import { classifyInput, broadcastable, selectBroadcastTargets, pasteForTarget, pasteRunsLines, isMouseReport, busyState } from './broadcast.js';
import { PANE_TYPES, registerPaneType, paneActions, paneChips, tabHeaders, addMenuProviders, pasteWatchers, addMenuSnapshots, linkProviders, registerTerminalLinkProvider } from './pane-registry.js';
import { createBroadcastController } from './terminal-broadcast.js';
import { createDragController } from './terminal-drag.js';
import { shortcutOf, register, registerFloatingTerminalCommands, run as runCommand, get as getCommand } from './commands.js';
import { marks as newMarks, newDot } from './whats-new.js';
import { CommandBlocks, installCommandBlocks, isFailed } from './cmdblocks.js';
import { installTermSearch, closeTerminalSearch, openTerminalSearch, openWorkspaceSearch } from './termsrch.js';
import { HIGHLIGHT_LIMIT } from './termsrch-model.js';
import { TermMask } from './termmask.js';
import { TerminalEdits } from './term-edits.js';
import { installTermHints, closeTermHints } from './termhints.js';
import { AgentChat } from './agent-chat.js';
import { syncChatFeed } from './chat-changes.js';
import { AgentRail, syncTermBodyRail } from './agentrail.js';
import { logicalLines } from './agentrail-model.js';
import { checkChip, locateCommandRow } from './checkchip-model.js';
import { planChip, openPlan } from './agentplan.js';
import { planOf, chipText } from './agentplan-model.js';
import { continueChip } from './agentcontinue.js';
import { interruptItem, interruptChip } from './interrupt.js';
import { restartItem } from './restart.js';
import { unmanagedAgents as manualAgentsOf, askText, targetKey } from './manual-agents.js';
import { takeoverOffer, takeoverHint, takeoverWhenIdle, takeoverConfirmText } from './takeover-model.js';
import { createImeGuard, bindImeGuard, isImeOwned } from './ime.js';
import { noteFocus, forget, previousOf, landed } from './lastterm-model.js';
import { tabIndexForDigit, digitForTab } from './tabkeys-model.js';
import { agentNewline, agentCtrlEnter, isShiftEnter, isCtrlEnter } from './shiftenter.js';
import { stepTab, paneToward } from './panenav-model.js';
import { createResizeGate } from './ptyresize.js';
import { optionIsMetaFor, optionMetaOnKey } from './optionmeta.js';
import { fontFamilyFor, clampFont, zoomStep, pinchSize, zoomHint } from './termfont.js';
import { bindXtermTheme, terminalDisplay } from './term-scheme.js';
import { firstTerminalPaint } from './terminal-paint.js';
import { agentNotifyItems, registerAgentNotifyCommands, workspaceLevel } from './agentnotify.js';
import { agentBudgetItems, launchBudgetSummary, openBudgetPanel } from './agentbudget.js';
import { createVisiblePoller, bindPageVisibility } from './polling.js';
import { terminalCreatorLines } from './terminal-creator-model.js';

// The ＋ menu lists recently started CLIs first (api.md v1.21).
const RECENT_CLIS = () => activeSlot('loom.agent.recent');
// Recently launched CLIs of the host on screen, most recent first (the ＋ menu's order).
export const recentCLIs = () => store.get(RECENT_CLIS(), []);
// useCLI puts `name` first in that list: the ＋ menu's order, 「再开一个」, the
// task dialog's CLI all follow it.
export function useCLI(name) {
  store.set(RECENT_CLIS(), rememberCLI(store.get(RECENT_CLIS(), []), name));
}
const SEEN = 'loom.seen';
// Typing while HTTP fallback is also unreachable must never look accepted:
// report the loss once per burst instead of one toast per byte chunk.
let lostInputToastAt = 0;
let WebglAddon = null;
import('/vendor/xterm/addon-webgl.mjs').then((m) => {
  WebglAddon = m.WebglAddon;
  // Batch visibility reads before DOM/WebGL writes to avoid K interleaved layouts.
  const targets = [];
  for (const p of viewPanes()) {
    if (p.kind === 'terminal' && p.opened && !p.released && !p.gl && !p.chat?.active && p.host?.offsetWidth) targets.push(p);
  }
  for (const p of targets) {
    p.attachWebgl();
    const render = p.term?._core?._renderService;
    if (p.gl && typeof render?._renderRows === 'function') render._renderRows(0, p.term.rows - 1);
  }
}, () => { /* DOM renderer */ });

// WKWebView confirms a CJK candidate as: marked keydown (keyCode 229) →
// compositionend → the same Enter redispatched without isComposing. xterm's
// composition helper sees the redispatch as a real Enter and sends CR, so
// confirming a candidate runs the line. The app-level guard (also used by the
// composer, address bar and rename fields) owns that pending Enter.
//
// Reject it through xterm's own attachCustomKeyEventHandler: returning false
// makes xterm ignore the event without cancelling propagation, so the page's
// other keydown listeners (tests, dialogs, future shortcuts) still observe it.
// The group's committed text still goes out through xterm's compositionend
// path, and a later explicit Enter is not owned.
//
// The same handler turns Shift+Enter into the Agent CLI's newline sequence
// (shiftenter.js); newline() returns null for plain shells. The keydown is
// prevented so its keypress (which xterm would send as CR) never fires.
//
// xterm keeps one custom key handler per terminal, so the pane's own key
// rule (`onKey`, true when it took the keydown: the ⌃V image paste) shares
// it too, after the IME guard.
// On the Mac, with 「左 Option 作为 Meta」, the Option keydown itself decides
// whether the next Option+key is Meta (optionmeta.js).
const termImeBound = new WeakSet();
function bindTerminalIme(term, newline, onKey, ctrlEnter = null) {
  const ta = term?.textarea;
  if (!ta || termImeBound.has(term)) return;
  termImeBound.add(term);
  const guard = createImeGuard();
  bindImeGuard(ta, guard);
  const flushComposition = () => term._core?._compositionHelper?.flushPendingComposition?.();
  term.attachCustomKeyEventHandler((e) => {
    const meta = isMac ? optionMetaOnKey(app.settings.termOptionMeta, e) : null;
    if (meta !== null && term.options.macOptionIsMeta !== meta) term.options.macOptionIsMeta = meta;
    if (e.type === 'keydown') {
      const helperComposing = !!term._core?._compositionHelper?.isComposing;
      if (e.keyCode === 229 && !guard.composing && !helperComposing && e.key !== 'Enter' && e.code !== 'Enter' && e.code !== 'NumpadEnter' && e.key !== 'Tab' && e.code !== 'Tab') return true;
      if (guard.ownsKeyDown(e)) return false;
      if (onKey) {
        if (e.keyCode !== 16 && e.keyCode !== 17 && e.keyCode !== 18 && e.keyCode !== 20 && e.keyCode !== 91 && e.keyCode !== 93) flushComposition();
        if (onKey(e)) return false;
      }
    } else if (e.type === 'keypress') {
      if (guard.composing || e.isComposing === true || e.keyCode === 229
        || (guard.pending() && (e.key === 'Enter' || e.charCode === 13 || e.keyCode === 13))) {
        return false;
      }
    }
    const seq = (isShiftEnter(e) && newline())
      || (typeof isCtrlEnter === 'function' && isCtrlEnter(e) && ctrlEnter?.());
    if (!seq) return true;
    if (e.type === 'keydown') { flushComposition(); e.preventDefault(); term.input(seq, true); }
    return false;
  });
}

// TM-04: a divider drag (body.dragging) or window resize holds PTY resizes.
let fontGesture = null; // the pane owning an explicit WebKit pinch gesture
let syncRemotePoller = () => {}; // armed inside initTerminals once panes exist
const resizeGate = createResizeGate({ isDragging: () => !!fontGesture || document.body.classList.contains('dragging') });
window.addEventListener('blur', () => { fontGesture = null; resizeGate.dragEnded(); });

// delivery.js (v1.22 #6) registers how an agent paste-as-reference is sent,
// and its deliver() for other page text an Agent gets, so this module does not
// import the delivery layer back.
let agentPaste = null;
export const setAgentPaste = (fn) => { agentPaste = fn; };
// FT13-03: quickcommands.js owns typing a command into a shell (busy check,
// paste rules) and registers the command block's 「重新运行」 here.
let blockRerun = null;
export const setBlockRerun = (fn) => { blockRerun = fn; };
// FT126-01: automation.js owns 「失败自动回传」 and registers the block menu's
// handoff entries ({on(), cached(pane), load(pane), set(pane, seq, on)}).
let blockHandoff = null;
export const setBlockHandoff = (h) => { blockHandoff = h; };
let agentDeliver = null;
export const setAgentDeliver = (fn) => { agentDeliver = fn; };
// agents.js owns Agent-title writes and their cross-entry reply ordering.
let agentRename = null;
export const setAgentRename = (fn) => { agentRename = fn; };

// FT18-02: the family comes from the setting (termfont.js keeps the default
// list behind the user's own). FT38-03: ⌘= / ⌘- / pinch add a temporary
// zoom on top of the font size setting, for this window and run only.
let fontZoom = 0;
const termFontSize = () => clampFont(app.settings.termFont + fontZoom);
const enc = new TextEncoder();
const isXtermMouseReport = (d) => typeof d === 'string' && isMouseReport(d);
// FT34-04 (handed.js): (pane, data) → true when it keeps this input back.
let inputHold = null;
export const setInputHold = (fn) => { inputHold = fn; };

const panes = new HostScopedMap();    // pane key ("terminal:<id>") -> pane
const pendingSplits = new HostScopedMap(); // source pane -> in-flight visual placeholders
let pendingNewTab = null;
let pendingNewSerial = 0;
const pendingNewTabs = new HostScopedMap();
const spaces = new HostScopedMap();   // context key -> {el, tabEls: Map, order: [pane key] most-recent-first}
const termCtx = new HostScopedMap();  // terminal id -> context key
const recentTerms = new HostScopedMap(); // host -> 'all': {ws, ctx, id} focused most recently
// perf_storm: every pane's stream output goes through one batch. An off-screen
// pane is written in one batch every 100 ms; the pane on screen is written in
// the task its bytes arrived in, so its echo does not wait. See termbatch.js.
const termBatch = new TermBatch();
// rAF stops in a hidden tab. Hand off queued output on both transitions so
// replay-ready callbacks and later hidden output never wait for that frame.
// Coming back, hand every pane what it is owed before the user looks at it.
if (typeof document !== 'undefined') {
  document.addEventListener('visibilitychange', () => {
    termBatch.flushAll();
    if (!document.hidden) {
      for (const p of panes.values()) {
        if (p._updateDirty && visiblePane(p.key)) { p._updateDirty = false; p.update(); }
        p.sendViewerReady?.();
      }
      const fp = floating?.pane;
      if (fp?._updateDirty && floating.visible(fp)) { fp._updateDirty = false; fp.update(); }
      if (typeof refreshAgentState === 'function') refreshAgentState();
    }
  });
}
// A title event is the one stream message that touches the UI. A CLI can
// change its title far more often than the user acts; one pane-header update
// and one tab-strip rebuild per frame is enough, and unchanged titles are not
// revisited at all.
const titleUiSoon = soon(() => {
  const activeHost = activeHostID();
  const activeCtx = cur();
  let dirtyTabs = false;
  // Every host's panes: a parked host's pane keeps its title current too.
  for (const host of panes.hosts()) {
    for (const p of panes.bound(host).values()) {
      if (!p.titleDirty || p.released) continue;
      p.titleDirty = false;
      const floated = isFloating(p);
      if (host === activeHost && p.ws === app.wsId && p.ctx === activeCtx) dirtyTabs = true;
      const shown = floated ? floating.visible(p) : (host === activeHost && visiblePane(p.key));
      if (shown) { p._updateDirty = false; p.update(); }
      else p._updateDirty = true;
      if (floated) floating.paint();
    }
  }
  const p = floating?.pane;
  if (p?.titleDirty && !p.released) {
    p.titleDirty = false;
    if (p.hostID === activeHost && p.ws === app.wsId && p.ctx === activeCtx) dirtyTabs = true;
    if (floating.visible(p)) { p._updateDirty = false; p.update(); }
    else p._updateDirty = true;
    floating.paint();
  }
  if (dirtyTabs) renderTabs();
}, 16);
function noteTitle(pane, title) {
  pane.wsTitle = { title, at: Date.now(), socket: pane.sock, generation: pane.sock?.generation };
  if (title === pane.info.title) return;
  const before = pane.label();
  pane.refreshing?.abort();
  pane.refreshing = null;
  pane.info.title = title;
  if (pane.label() === before) return;
  pane.titleDirty = true;
  titleUiSoon();
}
// The Mac shell's window key state, pushed over the native bridge. Inside its
// WKWebView a native child view (the browser pane) can hold the first
// responder; the page then reports document.hasFocus() false although this
// window is the one the user is working in. The shell's key state is the
// honest "this client is active" signal for geometry ownership.
let nativeWindowKey = null;
let windowFocus = 0;
// every live pane of every workspace; the evicted ones of the current
// workspace are released (revived when shown), the others are dropped
// One status poller per Argo worktree, shared by every pane showing it. The
// terminal response carries the initial summary; a poller exists only while
// the worktree is pending/running, so mounting ten panes with a finished
// setup makes zero status requests.
const setupWatch = new HostScopedMap();
export function watchSetup(worktree, onChange, hostID = activeHostID()) {
  // A poller keeps asking the host it started on, whatever the page shows later.
  const targetHost = hostID || activeHostID();
  const watches = setupWatch.bound(targetHost);
  let w = watches.get(worktree);
  if (!w) {
    w = { subs: new Set(), failures: 0, poller: null, unbindVisibility: null };
    w.poller = createVisiblePoller({
      load: () => apiFor(targetHost).worktreeSetupStatus(worktree),
      onData: (st) => {
        if (!watches.has(worktree)) return null;
        w.failures = 0;
        for (const fn of [...w.subs]) fn(st);
        if (st.state === 'pending' || st.state === 'running') return 1500;
        w.poller.stop();
        return null;
      },
      onError: () => {
        if (!watches.has(worktree)) return null;
        // A failed read (the page may be offline) keeps the last state and
        // retries with a capped backoff; only a terminal state ends the poll.
        w.failures++;
        return Math.min(30000, 1500 * 2 ** (w.failures - 1));
      },
    });
    w.unbindVisibility = bindPageVisibility(w.poller);
    watches.set(worktree, w);
  }
  w.subs.add(onChange);
  w.poller.start();
  return () => {
    w.subs.delete(onChange);
    if (!w.subs.size) {
      w.unbindVisibility();
      if (watches.get(worktree) === w) watches.delete(worktree);
    }
  };
}
// The pool outlives workspace switches (parked panes keep their sockets), so its
// keys name the host too.
const poolKey = (id, hostID = activeHostID()) => resourceKey(hostID, 'terminal', id);
const pool = new TermPool({
  max: termPoolMax(app.settings.performanceMode),
  isPinned: (_id, pane) => pane?.isOnScreen?.() === true,
  release: (p) => { if (panes.bound(p.hostID).get(p.key) === p) p.release(); else p.dispose(); },
});
let floating = null, floatingLoaded = false;
const isFloating = (p) => floating?.owns(p) || false;
const viewPanes = () => [...new Set([...panes.values(), ...(floating?.pane ? [floating.pane] : [])])];
export const floatingTerminalState = () => sanitizeFloatingTerminal(floating?.state);
export const floatingHasFocus = () => !!floating?.hasFocus();
export const floatTerminal = (id) => floating?.open(panes.get(termKey(id))) || false;
function carryFloatingLayout() {
  if (!floating) return;
  if (!app.wsId) {
    if (floatingLoaded) app.ui.floatingTerminal = floatingTerminalState();
    return;
  }
  if (!floatingLoaded) {
    floatingLoaded = true;
    floating.restore(app.ui.floatingTerminal);
  }
  app.ui.floatingTerminal = floatingTerminalState();
  saveUi();
}
// TM-06: WebGL contexts have their own, smaller budget. A page gets about 16
// (Chromium then drops the oldest created, WebKit the least recently drawn,
// and that pane stayed on the DOM renderer for good). The 12 most recently
// shown panes keep theirs; a hidden pane past that gives its context back and
// gets one again the next time it is shown. Keyed by pane key.
export const WEBGL_MAX = 12;
const webglPool = new TermPool({ max: WEBGL_MAX, release: (p) => p.dropWebgl() });
let root, tabsEl, bodyEl, addBtn, moreBtn, syncSessionTitle;
let tabsSignature = ''; // what the strip last scrolled for (renderTabs)
let workspaceState = 'idle'; // idle | loading | unknown | ready
let workspaceIssue = null;    // {message, retry}
// N4: workspaces this page left while shown → their terminal infos then.
const visited = new HostScopedMap();
// The current workspace is shown from `visited`; its list read is in flight.
let settling = false;
let settlingIds = new Set(); // the terminals it was drawn with
let noticeEl = null;
let blockMenu = () => null; // command-block menu, set by initTerminals
let lastSelection = () => null; // (ctx) -> latest code selection, set by main
// One in-place tab rename at a time. The draft lives here (not in the input),
// so a sidebar/agent re-render never loses what the user is typing.
let renaming = null; // {id, key, pane, value, original, saving, error, focusPending, composing}

export const setSelectionSource = (fn) => { lastSelection = fn; };
const cur = () => app.ui.ctx;
const T = () => ctxUi(cur());
export const paneKey = (leaf) => `${leaf.k}:${leaf.id}`;
const termKey = (id) => 'terminal:' + id;
// A terminal record says which host owns its ptyd.
const withHost = (info, hostID = info?.hostID || activeHostID()) => ({ ...info, hostID });

// ---------- broadcast input (docs/api.md v1.37) ----------
let copyOnSelectSaid = false; // FT69-04
const activeTab = () => { const t = T(); return t?.tabs.find((x) => x.id === t.active) || null; };
const tabPanes = (tab) => leafKeys(tab?.tree).map((k) => panes.get(k)).filter(Boolean);
const {
  broadcasts, broadcastMeta, broadcastWs, broadcastOut,
  paneBroadcastInfo, allTabInfos, broadcastPanesOf,
  broadcasting, broadcastCount, broadcastSummary,
  applyBroadcast, setBroadcastMember, broadcastMember,
  noteBusyEnter, reconcileBroadcast, pruneMissingBroadcasts,
  startBroadcast, stopBroadcast, toggleBroadcast,
  guardBroadcastEnter, noteBroadcastConfirmed,
} = createBroadcastController({
  activeTab, tabPanes, panes, tabOf: (ctx, key) => tabOf(ctx, key),
  dedupeHeads: (tab) => dedupeHeads(tab), renderTabs: () => renderTabs(),
  isFloating: (p) => isFloating(p),
});
export { broadcasting, broadcastCount, broadcastSummary, setBroadcastMember, startBroadcast, stopBroadcast, toggleBroadcast };
// What pasteGuard needs from a pane: an unopened xterm counts as 2004 off,
// like pasteForTarget sends it.
const pasteModes = (p) => ({ pane: p, bracketedMode: p.bracketedMode, alternate: p.term?.buffer.active.type === 'alternate' });

// Identity of the unmanaged observation. Observed model, compacting, and
// effort changes propagate so Chat UI refreshes immediately on /model, /effort,
// and compaction without waiting for unrelated state transitions.
const unmanagedSignature = (u) => (u?.engine ? [u.engine, u.name || '', u.process || '', u.session?.id || '', u.title || '', u.state || '', u.stateText || '', u.unread, ...(u.waitingIDs || []), u.ask?.text || '', (u.ask?.options || []).join('\u0000'), u.usage?.model || '', u.compacting ? '1' : '', u.compactingAt || '', u.effort || ''].join('|') : '');

// ---------- split tree ----------
const leaves = (n) => (!n ? [] : n.k ? [n] : [...leaves(n.a), ...leaves(n.b)]);
const leafKeys = (n) => leaves(n).map(paneKey);
const treeHasKey = (n, key) => (!n ? false : n.k ? paneKey(n) === key : treeHasKey(n.a, key) || treeHasKey(n.b, key));
function addTreeKeys(n, out) { if (!n) return; if (n.k) { out.add(paneKey(n)); return; } addTreeKeys(n.a, out); addTreeKeys(n.b, out); }
function replaceLeaf(n, key, repl) {
  if (n.k) return paneKey(n) === key ? repl : n;
  return { ...n, a: replaceLeaf(n.a, key, repl), b: replaceLeaf(n.b, key, repl) };
}
function removeLeaf(n, key) {
  if (!n) return null;
  if (n.k) return paneKey(n) === key ? null : n;
  const a = removeLeaf(n.a, key), b = removeLeaf(n.b, key);
  if (!a) return b;
  if (!b) return a;
  return { ...n, a, b };
}
// saved layouts from before pane types: {t: id}
function migrate(n) {
  if (!n || typeof n !== 'object') return null;
  if (n.t) return { k: 'terminal', id: n.t };
  if (n.k) return PANE_TYPES.has(n.k) ? n : null;
  const a = migrate(n.a), b = migrate(n.b);
  if (!a) return b;
  if (!b) return a;
  return { d: n.d === 'v' ? 'v' : 'h', r: typeof n.r === 'number' ? n.r : 0.5, a, b };
}
const tabOf = (ctx, key) => app.ui.contexts[ctx]?.tabs?.find((t) => treeHasKey(t.tree, key));
// Persist a pane's own view state in its existing layout leaf. The pane and
// tab lookup keep the write on the current host, workspace, context and run;
// undefined removes just that field and every other layout field stays as is.
export function savePaneLeaf(key, fields) {
  const p = panes.get(key), tab = p && tabOf(p.ctx, key);
  const leaf = tab && leaves(tab.tree).find((n) => paneKey(n) === key);
  if (!leaf) return false;
  for (const [field, value] of Object.entries(fields)) {
    if (value === undefined) delete leaf[field];
    else leaf[field] = value;
  }
  saveUi();
  return true;
}

// ---------- pane types ----------
export { PANE_TYPES, registerPaneType, paneActions, paneChips, tabHeaders, addMenuProviders, pasteWatchers, addMenuSnapshots, registerTerminalLinkProvider };
function renderTabHeaders(el, tab, ctx) {
  const nodes = tabHeaders.flatMap((fn) => fn(tab, ctx) || []);
  let head = el.querySelector(':scope > .tab-headers');
  el.classList.toggle('has-tab-headers', nodes.length > 0);
  if (!nodes.length) { head?.remove(); return; }
  if (!head) { head = h('div.tab-headers'); el.prepend(head); }
  if (nodes.length !== head.children.length || nodes.some((n, i) => n !== head.children[i])) head.replaceChildren(...nodes);
}
export function refreshTabHeaders() {
  for (const [ctx, s] of spaces) for (const el of s.tabEls.values()) if (el._tab) renderTabHeaders(el, el._tab, ctx);
}

// ---------- pane-head usage popover / more menu (T10) ----------
let usagePop = null, usagePane = null, usageAnchor = null;
function usageRows(u) {
  const m = usageMetrics(u);
  const row = (label, value, note, warn, title) => h('div.up-row', h('span.k', note ? [label, h('small', note)] : label), h('span.v' + (warn ? '.warn' : ''), { title }, value));
  const spend = consumptionRows(m);
  const context = m.percent === null ? (m.context || '—') : `${m.context || '—'} / ${m.window || '—'} · ${m.percent}%`;
  const contextNote = m.contextEstimate ? m.contextEstimateLabel : '当前上下文窗口';
  const contextTitle = m.contextEstimate ? m.contextEstimateNote : (m.contextNote || undefined);
  return [
    m.model === null ? null : row('模型', m.model, '原生会话当前模型'),
    row('上下文占用', context, contextNote, m.contextWarn, contextTitle),
    row('压缩', m.compactions === null ? (m.compactionNote ? '统计中' : '—') : `${m.compactions} 次`, '由 CLI 报告的压缩次数', false,
      m.compactions === null && m.compactionNote ? m.compactionNote : undefined),
    // Cumulative counters are their own rows, so the cache reads (the context
    // read again on every request, far larger than the rest) are never taken
    // for fresh input.
    spend.length ? h('div.up-sub', '整个会话累计（不是当前上下文占用）') : row('累计消耗', '—', '整个会话累计，不是当前上下文占用', false, m.missingWhy),
    ...spend.map((r) => row(r.label, r.value, r.note)),
    row('缓存命中', m.cacheHit === null ? '—' : `${m.cacheHit}%${m.cacheCold ? ' · 未预热' : ''}${cacheExpiryNote(u)}`,
      u?.cache ? `未命中 ${Number.isFinite(u.cache.misses) && u.cache.misses >= 0 ? u.cache.misses : '—'} 次${u.cache.missCause ? '，最近原因：' + u.cache.missCause : ''}${m.cacheNote ? '，' + m.cacheNote : ''}` : null,
      false, m.cacheHit === null ? m.missingWhy : undefined),
    row('5 小时额度', m.fiveHourText, null, m.fiveHourWarn, m.fiveHourTitle),
    m.sevenDay === null ? null : row('7 天额度', m.sevenDayText, null, m.sevenDayWarn, m.sevenDayTitle),
  ].filter(Boolean);
}
// Feature modules add actions under the popover's rows: fn(pane) → Node |
// null, called on every refill (FT7-02 「现在压缩」).
export const usagePopActions = [];
let usageDialog = null;
let usageFloated = false;
function fillUsagePopover(pane) {
  if (!usagePop) return;
  const body = usagePop.querySelector('.up-body');
  body.replaceChildren(...usageRows(pane.usageOf()), ...usagePopActions.map((fn) => fn(pane)).filter(Boolean));
}
function positionUsagePop(anchor) {
  if (!usagePop) return;
  if (!anchor?.isConnected) { closeUsagePopover(); return; }
  const r = anchor.getBoundingClientRect();
  const b = usagePop.getBoundingClientRect();
  const left = Math.min(Math.max(8, r.left), window.innerWidth - b.width - 8);
  let top = r.bottom + 6;
  if (top + b.height > window.innerHeight - 8) top = Math.max(8, r.top - b.height - 6);
  usagePop.style.left = `${left}px`;
  usagePop.style.top = `${top}px`;
}
export function closeUsagePopover({ focus = false } = {}) {
  const d = usageDialog;
  usageDialog = null;
  d?.remove();
  if (!usagePop) return;
  const anchor = usageAnchor;
  usagePop.remove(); usagePop = null; usagePane = null; usageAnchor = null; usageFloated = false;
  if (anchor) { anchor.setAttribute('aria-expanded', 'false'); if (focus && document.contains(anchor)) anchor.focus(); }
}
function toggleUsagePopover(pane, anchor) {
  if (usagePop && usagePane === pane && usageAnchor === anchor) { closeUsagePopover(); return; }
  closeUsagePopover();
  usagePane = pane; usageAnchor = anchor; usageFloated = Boolean(pane?.floating);
  usagePop = h('div.usage-pop', { 'data-native-overlay': true, role: 'dialog', 'aria-label': '用量详情', tabindex: '-1' },
    h('div.up-head', h('b', '用量'), h('span.hint', '上下文占用与累计消耗分开显示'),
      h('button.icon-btn', { type: 'button', title: '关闭', 'aria-label': '关闭用量详情', onclick: () => closeUsagePopover({ focus: true }) }, icon('x'))),
    h('div.up-body'));
  (document.getElementById('overlays') || document.body).append(usagePop);
  usageDialog = typeof registerDialog === 'function' ? registerDialog({
    close: () => closeUsagePopover({ focus: false }),
    onShortcut: (id) => { if (id === 'closeTab') closeUsagePopover({ focus: true }); },
  }) : null;
  fillUsagePopover(pane);
  anchor.setAttribute('aria-expanded', 'true');
  positionUsagePop(anchor);
  usagePop.focus();
}
document.addEventListener('pointerdown', (e) => {
  if (!usagePop || (usageDialog && !usageDialog.isTop()) || menuOpen()) return;
  if (usagePop.contains(e.target) || usageAnchor?.contains(e.target)) return;
  closeUsagePopover();
}, true);
document.addEventListener('keydown', (e) => {
  if (!usagePop || e.defaultPrevented || isImeOwned(e) || (usageDialog ? !usageDialog.isTop() : dialogOpen()) || menuOpen()) return;
  if (e.key === 'Escape') {
    e.preventDefault(); e.stopPropagation();
    closeUsagePopover({ focus: true });
    return;
  }
  if (e.key === 'Tab' && !e.metaKey && !e.ctrlKey && !e.altKey) {
    e.preventDefault(); e.stopPropagation();
    const items = [...(usagePop.querySelectorAll?.('button:not([disabled]), [tabindex]:not([tabindex="-1"])') || [])]
      .filter((el) => !el.hidden && !el.disabled && (el.offsetParent === undefined || el.offsetParent !== null));
    if (!items.length) { usagePop.focus?.(); return; }
    const i = items.indexOf(document.activeElement);
    const next = e.shiftKey
      ? (i <= 0 ? items[items.length - 1] : items[i - 1])
      : (i < 0 || i >= items.length - 1 ? items[0] : items[i + 1]);
    next?.focus?.();
  }
}, true);
window.addEventListener('resize', () => { if (usagePop) positionUsagePop(usageAnchor); });
bus.on('workspace', () => closeUsagePopover());
bus.on('host', () => closeUsagePopover());
bus.on('context', () => closeUsagePopover());
bus.on('terminal-disposed', ({ id, hostID } = {}) => {
  if (usagePane && usagePane.id === id && sameHostID(usagePane.hostID, hostID)) closeUsagePopover();
});
bus.on('settings-visibility', (open) => { if (open) closeUsagePopover(); });
bus.on('overview-visibility', (open) => { if (open) closeUsagePopover(); });
bus.on('floating-terminal', (st) => {
  if (!usagePop) return;
  if (usageFloated && (!st || st.collapsed || st.id !== usagePane?.id || !sameHostID(st.hostID, usagePane?.hostID))) closeUsagePopover();
  else if (!usageFloated && st && st.id === usagePane?.id && sameHostID(st.hostID, usagePane?.hostID)) closeUsagePopover();
});

// FT81-01: hand a CLI typed into a plain terminal to Argo. The menu offers
// it only with a bound native session; while the CLI works or asks, the
// entry waits for it to stop and prompts once (takeover-model.js).
const takeoverHinted = new Set();
function takeoverItem(pane) {
  const offer = takeoverOffer(pane.agent ? null : pane.info.unmanaged);
  if (!offer) return null;
  return offer.kind === 'ready' ? { label: offer.label, icon: 'agents', onClick: () => takeOver(pane) }
    : offer.kind === 'wait' ? { label: offer.label, title: '它停下后提示一次', onClick: () => { pane.takeoverArmed = true; toast('它停下后会提示你转为托管'); } }
    : { label: offer.label, disabled: true, title: '只有认出原生会话的 Claude / Codex 能续接' };
}
function openTakeoverMenu(pane, anchor) {
  const item = takeoverItem(pane);
  if (!item) return;
  const r = anchor.getBoundingClientRect();
  contextMenu(r.left, r.bottom + 4, [item], { anchor, label: '未托管 Agent' });
}
let takingOver = false;
async function takeOver(pane) {
  const hostID = pane.hostID, ws = pane.ws;
  const u = pane.info.unmanaged;
  if (takingOver || pane.agent || takeoverOffer(u)?.kind !== 'ready') return;
  const inSourceScope = () => activeHostID() === hostID && app.wsId === ws;
  const valid = () => !pane.released && (pane.floating || (inSourceScope() && panes.get(pane.key) === pane));
  const checkTarget = () => {
    if (valid()) return true;
    toast('页面或终端已切换，请回到原终端再转为托管', 'warn');
    return false;
  };
  const name = cliLabel(u.name || u.engine);
  if (!checkTarget()) return;
  if (!(await confirmDialog(`把 ${name} 交给 Argo 托管？`, takeoverConfirmText(name, u.session.engine), { ok: '转为托管' }))) return;
  if (!checkTarget()) return;
  const hostApi = apiFor(hostID);
  takingOver = true;
  let info;
  try {
    info = await hostApi.takeOverTerminal(pane.id, { ws, context: pane.ctx, ...size() });
  } catch (e) {
    if (!valid() || !inSourceScope()) return;
    if (e.status === 409 && e.body?.code === 'busy') {
      pane.takeoverArmed = true;
      toast(`${e.message}；它停下后会再提示你`, 'warn');
    } else if (e.status === 409 && e.body?.terminal && focusTerminal(e.body.terminal)) toast('这个会话已在运行，已切到它的终端');
    else toastError('转为托管失败：', e);
    return;
  } finally {
    takingOver = false;
  }
  // Floating may keep the source request alive across views; the response must
  // not be adopted or swapped into a replacement host/workspace.
  if (!valid() || !inSourceScope()) { if (inSourceScope()) adoptTerminal(info); return; }
  swapPaneTerminal(pane, info);
  bus.emit('agents-changed');
}
// swapPaneTerminal puts terminal info where pane old is (same tab, same
// split). Old's shell ends when loomd saw it alone in its foreground again
// (oldTerminalFree); a wrapper script still running after the CLI keeps it,
// in a tab of its own (BG133-02).
function swapPaneTerminal(old, info) {
  if (!old || !info?.id || info.id === old.id) return;
  const hostID = old.hostID || activeHostID();
  info = withHost(info, hostID);
  const hostApi = apiFor(hostID);
  const ctx = old.ctx;
  const tab = tabOf(ctx, old.key);
  const floated = isFloating(old);
  const newKey = termKey(info.id);
  if (floated) {
    floating.replace(info.id);
    if (!info.oldTerminalFree) {
      old.el.classList.remove('in-floating-terminal');
      pool.unpin(poolKey(old.id, old.hostID));
    }
  }
  app.terms.set(info.id, info);
  let p = panes.get(newKey) || pool.get(poolKey(info.id, hostID));
  const dirtyContexts = new Set();
  if (p) {
    panes.set(newKey, p);
    p.observeTerminal?.(info);
    if (tab) {
      termCtx.set(info.id, ctx);
      for (const [cKey, c] of Object.entries(app.ui.contexts || {})) {
        if (!c?.tabs?.length) continue;
        for (const t of [...c.tabs]) {
          if (t === tab || !treeHasKey(t.tree, newKey)) continue;
          t.tree = removeEven(t.tree, newKey);
          if (!t.tree) {
            const idx = c.tabs.indexOf(t);
            if (idx >= 0) c.tabs.splice(idx, 1);
            broadcasts.delete(t.id);
            broadcastMeta.delete(t.id);
            broadcastWs.delete(t.id);
            zoomed.delete(t.id);
            if (c.active === t.id) c.active = (c.tabs[idx] || c.tabs[idx - 1])?.id || null;
          } else {
            if (t.focus === newKey) t.focus = leafKeys(t.tree)[0];
            reconcileBroadcast(t);
          }
          const os = spaces.get(cKey);
          if (os) os.order = os.order.filter((x) => x !== newKey);
          dirtyContexts.add(cKey);
        }
      }
    } else if (!termCtx.has(info.id)) {
      termCtx.set(info.id, ctx);
    }
  } else {
    termCtx.set(info.id, ctx);
    p = PANE_TYPES.get('terminal').create({ k: 'terminal', id: info.id });
    if (!p) return;
    panes.set(p.key, p);
  }
  if (tab) {
    if (treeHasKey(tab.tree, newKey)) {
      tab.tree = removeEven(tab.tree, old.key);
    } else {
      tab.tree = replaceLeaf(tab.tree, old.key, { k: 'terminal', id: info.id });
    }
    if (tab.focus === old.key) tab.focus = p.key;
  }
  const s = spaces.get(ctx);
  if (s) {
    const replaced = s.order.map((x) => (x === old.key ? p.key : x));
    s.order = replaced.filter((x, i) => replaced.indexOf(x) === i);
  }
  old.takeoverToast?.remove();
  if (info.oldTerminalFree) {
    old.dispose({ closed: true });
    panes.delete(old.key);
    app.terms.delete(old.id);
    termCtx.delete(old.id);
    hostApi.deleteTerminal(old.id).catch(() => { /* already gone */ });
  } else {
    panes.set(old.key, old);
    termCtx.set(old.id, ctx);
    ctxUi(ctx).tabs.push({ id: `tab-${old.id}-${Date.now().toString(36)}`, tree: { k: 'terminal', id: old.id }, focus: old.key });
    if (s && !s.order.includes(old.key)) s.order.push(old.key);
    toast('原终端里还有程序在运行，未关闭；已移到新标签');
  }
  saveUiNow();
  if (tab) reconcileBroadcast(tab);
  for (const otherCtx of dirtyContexts) if (otherCtx !== ctx) renderContext(otherCtx);
  renderContext(ctx);
  renderTabs();
  if (floated) floating.attach(p, { focus: !floating.state?.collapsed });
  else focusTerminal(info.id);
  bus.emit('terminals-changed');
}

const answerSource = (pane) => ({
  run: pane.agent?.run || 'unmanaged:' + pane.id,
  ws: pane.ws,
  terminal: pane.id,
  ctx: pane.ctx,
  hostID: pane.hostID || activeHostID(),
  ...(isFloating(pane) ? { floating: true } : {}),
  ...(!pane.agent ? { session: pane.info.unmanaged?.session, title: pane.label() } : {}),
});

// Entries other modules add to an Agent pane's 「会话操作」 menu: fn(pane)
// returns a menu item or null (delivery.js: the screenshot, FT22-03).
const paneMenuItems = [];
export const addPaneMenuItem = (fn) => { paneMenuItems.push(fn); };
function openPaneMenu(pane, anchor) {
  const r = anchor.getBoundingClientRect();
  anchor.setAttribute('aria-expanded', 'true');
  const rawCard = pane.card();
  const a = rawCard && !rawCard.hostID && pane.hostID ? { ...rawCard, hostID: pane.hostID } : rawCard;
  const items = [interruptItem(a), restartItem(a)].filter(Boolean);
  if (app.settings.workspaceMode === 'session' && pane.chat?.active) {
    const choices = (key, label, options) => ({ label, options, value: app.settings[key],
      onSelect: value => { app.settings[key] = value; saveSettings(); } });
    items.unshift(choices('chatWidth', '行宽', CHAT_WIDTHS), choices('chatTextSize', '字号', CHAT_SIZES), '-');
    const run = pane.agent?.run;
    if (pane.checkLast) items.push({
      label: '最近检查', sub: pane.checkEl.textContent, warn: pane.checkEl.dataset.tone === 'bad',
      onClick: () => { pane.chat.setActive(false, true); pane.jumpToCheck(); },
    });
    if (run) items.push({ label: '分叉会话…', icon: 'branch', onClick: () => bus.emit('fork-open', { run, source: { hostID: pane.hostID, ws: pane.ws, terminal: pane.id } }) });
  }
  if ((pane.agent && answerable(a)) || (!pane.agent && pane.info.unmanaged?.session?.id)) items.push(...answerMenuItems(answerSource(pane)));
  // FT81-01: a narrow pane hides the 「未托管」 tag; its entry stays here.
  const takeover = takeoverItem(pane);
  if (takeover) items.push(takeover);
  for (const fn of paneMenuItems) { const it = fn(pane); if (it) items.push(it); }
  const notify = agentNotifyItems(pane.agent?.run, pane.ws, { hostID: pane.hostID, card: a });
  if (items.length && notify.length) items.push('-');
  items.push(...notify);
  if (pane.agent) { if (notify.length) items.push('-'); items.push(...agentBudgetItems(pane.agent.run, { anchor: pane.moreBtn, hostID: pane.hostID, ws: pane.ws, card: a })); }
  if (!items.length) { anchor.setAttribute('aria-expanded', 'false'); return; }
  contextMenu(r.left, r.bottom + 4, items, { anchor, label: '会话操作' });
}

function setText(node, text) { if (node.textContent !== text) node.textContent = text; }

class TerminalPane {
  static NO_BROADCAST = Object.freeze({ tab: null, targets: Object.freeze([]) });
  static FOCUS_EXEMPT = 'button, input, textarea, select, a[href], [role="button"], [tabindex="0"], [contenteditable], .term-search, .term-hints, .term-edits, .dq-composer, .agent-rail, .pane-prev, .pane-banner';
  constructor(info, { lazy = false } = {}) {
    this.kind = 'terminal';
    this.id = info.id;
    // The pane, its socket and its requests belong to the host that created it;
    // the bare terminal id is only used through this bound client.
    this.hostID = info.hostID || activeHostID();
    this.ws = info.ws || app.wsId;
    this.key = termKey(info.id);
    this.info = info;
    this.opened = false;
    this.wheel = { events: 0, sends: 0 };
    this.wheelFrame = frameBatcher((all) => { this.wheel.sends++; this.sendNow(all); }, undefined, joinBytes);
    this.probes = []; // bounded startup observations after Enter
    this.logoEl = h('span.pane-logo');
    this.st = h('span.st.sm', { 'aria-hidden': 'true' });
    this.nameEl = h('span.nm');
    // WOW-06: 「上游出错」「等你回答」「退出码 1」 beside the CLI name; a click
    // opens the session info at its error or question block.
    this.stateChip = h('button.pane-agent-state', { type: 'button', hidden: true, 'aria-label': '查看 Agent 状态详情',
      onclick: () => bus.emit('agent-session-view', { run: this.agent?.run, hostID: this.hostID, ws: this.ws, ctx: this.ctx, view: this.stateChip.dataset.kind === 'waiting' ? 'ask' : 'error' }) });
    // CLI-8: the CLI's current native model (a wrapper's real model).
    this.modelEl = h('span.pane-model', { hidden: true });
    this.tagEl = h('span.pane-tag', { hidden: true });
    this.permEl = h('span.pane-perm', { hidden: true });
    this.remoteEl = h('span.pane-remote', { hidden: true }); // FT66-01 「→ host」
    // FT120-01: 「后台 N」 opens the background commands; FT81-01: the
    // 「未托管」 tag opens 「转为托管」.
    const tagAction = (e) => {
      const key = e.type === 'keydown';
      if (key && e.key !== 'Enter' && e.key !== ' ') return;
      if (this.tagEl.classList.contains('background-state') && this.agent) {
        if (key) { e.preventDefault(); e.stopPropagation(); }
        const run = this.agent.run, label = this.label(), hostID = this.hostID;
        void import('./bg-commands.js').then((m) => m.openBackground(run, label, hostID));
        return;
      }
      if (this.agent || !this.info.unmanaged?.engine) return;
      if (key) e.preventDefault();
      openTakeoverMenu(this, this.tagEl);
    };
    this.tagEl.addEventListener('click', tagAction);
    this.tagEl.addEventListener('keydown', tagAction);
    this.dirEl = h('span.dir');
    // FT30-01: 「rebase 中 3/7 · 2 个冲突」 while the pane's repository is mid-operation.
    this.gitOpEl = h('span.pane-git-op', { hidden: true });
    this.gitOpKey = '';
    // Link state lives in the header: short text, full sentence on hover, and
    // exhausted reconnects through the status bar's one entry (OR-021 r2).
    this.linkChip = h('span.pane-link-state', { hidden: true, role: 'status', tabindex: '-1' });
    this.linkChip.addEventListener('click', () => { if (this.linkCurrent?.kind === 'exhausted') manualReconnect(this.hostID); });
    this.linkChip.addEventListener('keydown', (e) => {
      if (e.key !== 'Enter' && e.key !== ' ') return;
      if (this.linkCurrent?.kind !== 'exhausted') return;
      e.preventDefault(); manualReconnect(this.hostID);
    });
    this.linkGate = new LinkNoticeGate();
    this.linkTimer = 0;
    this.linkInfo = {};
    this.linkCurrent = null;
    this.stopChip = h('span.pane-interrupted', { hidden: true, role: 'status' }); // 「已打断 · 撤回…」 (interrupt.js)
    this.usageFull = h('span.usage-full');
    this.usageMini = h('span.usage-mini');
    this.usageContext = h('span.usage-context');
    this.usageMeter = ctxMeter();
    this.usageEl = h('button.pane-usage', { type: 'button', hidden: true, title: '用量详情', 'aria-label': '用量详情', 'aria-haspopup': 'dialog', 'aria-expanded': 'false',
      onclick: (e) => toggleUsagePopover(this, e.currentTarget) }, this.usageFull, this.usageMini, this.usageContext, this.usageMeter);
    // FT29-03: the agent's last test/build/lint command; a click scrolls to
    // its line in this terminal, like the user-message rail.
    this.checkEl = h('button.pane-check', { type: 'button', hidden: true, 'aria-label': '最近一次测试或构建', onclick: () => this.jumpToCheck() });
    // FT7-01: how long a waiting Agent's prompt cache stays warm.
    this.cacheEl = h('span.pane-cache', { hidden: true });
    this.scopeBtn = h('button.pane-scope', { type: 'button', title: '切换工作区', onclick: () => bus.emit('run', 'switchContext') });
    this.changeBtn = h('button.pane-link', { type: 'button', hidden: true,
      title: `查看会话涉及的文件或工作区未提交改动 (${shortcutOf('reviewAgent')})`,
      onclick: () => bus.emit('agent-review', { hostID: this.hostID, ws: this.ws, ctx: this.ctx, run: this.agent?.run, terminal: this.id, cwd: this.info.cwdNow || this.info.cwd }) }, icon('diff'), h('span', '文件改动'));
    this.membersBtn = h('button.pane-link.pane-members', { type: 'button', hidden: true, title: '查看子代理和任务', 'aria-label': '查看子代理和任务', onclick: () => bus.emit('show-delegates', { hostID: this.hostID, ws: this.ws, ctx: this.ctx, terminal: this.id, intent: beginNavigation() }) }, '子代理');
    this.moreBtn = h('button.icon-btn.pane-more', { type: 'button', hidden: true, title: '会话操作', 'aria-label': '会话操作', 'aria-haspopup': 'menu', 'aria-expanded': 'false',
      onclick: (e) => openPaneMenu(this, e.currentTarget) }, icon('more'));
    // 拆分窗格头部右侧的小 ×（pane-close.js）；点击就是关闭窗格 ⌘W 的同一个函数。
    this.closeBtn = createPaneCloseButton(() => closePane(this.key));
    this.banner = h('div.pane-banner', { hidden: true, role: 'status' });
    // FT66-02 「到 host 的 ssh 已断开 · 重新连接」 (ssh-drop-model.js). Only
    // while a dropped session is on offer; the click types, nothing else does.
    this.sshEl = h('div.pane-ssh-drop', { hidden: true, role: 'group', 'aria-label': 'ssh 已断开' });
    this.sshShown = null;
    this.sshDismissed = '';
    this.sshRetriedAfter = 0;
    // FT110-02: with the banner focused, Enter is 「在此重新打开」.
    this.banner.addEventListener('keydown', (e) => {
      const action = this.banner.querySelector('.pane-reopen, .pane-agent-shell');
      if (e.key !== 'Enter' || e.target !== this.banner || !action) return;
      e.preventDefault();
      action.click();
    });
    this.bcastHint = h('span.pane-bcast-hint', { hidden: true, title: '广播输入不会发送到这个终端' }, '不接收广播');
    // FT160-01/02: a plain shell's broadcast switch, and whether it still runs
    // the previous command while the tab broadcasts.
    this.bcastBtn = h('button.pane-bcast', { type: 'button', hidden: true, onclick: () => { setBroadcastMember(this, this.bcastBtn.getAttribute('aria-pressed') !== 'true'); this.focus(); } }, '参与广播');
    this.bcastBusy = h('span.pane-bcast-busy', { hidden: true, title: '广播的输入会进入正在运行的程序，或排在它后面执行' }, '忙：上一条还没结束');
    this.host = h('div.xterm-host');
    // TM-08: shown only while the user reads scrollback and output arrives
    // below; back at the bottom (or on the alternate screen) it goes away.
    this.newOut = h('button.term-newout', { type: 'button', hidden: true, title: '回到底部', 'aria-label': '有新输出，回到底部',
      onclick: () => { this.scrollToBottom(); this.term?.focus(); } }, icon('chevronDown'), h('span', '新输出'));
    // FT18-04: at the top of a full scrollback the oldest lines are gone from
    // xterm; ptyd's replay (all-terminal search) may still have them.
    this.topNote = h('button.term-topnote', { type: 'button', hidden: true, title: '在全部终端中搜索（查 ptyd 保留的最近 1 MiB 输出）',
      onclick: () => openWorkspaceSearch() }, h('span', '更早的输出已不在终端里'), h('span.act', '在全部终端中搜索'));
    this.host.append(this.newOut, this.topNote);
    this.linkDown = null;
    this.suppressMouseReports = false;
    this.mouseReportCleanup = null;
    // Broadcast input source (broadcast.js): xterm marks mouse reports as
    // user input too, so the pane records which DOM gesture produced the next
    // onData. Paste events are marked for the same reason.
    this.inputSource = null;
    // MAC-02: input typed while the shell answers a ⌃V waits behind it.
    this.inputHold = new InputHold({
      run: ({ d, user, source }) => this.takeInput(d, user, source),
      settle: (answer) => this.settleControlV(answer),
      settleTimeoutMs: 5000,
    });
    this.clipNoted = false;
    this.pointerHeld = false;
    this.selectHint = ''; // FT69-03 hover text set while Option/Alt is held
    this.pointerMove = null;
    this.pointerUp = null;
    this._headUpdaters = [];
    this._headHadAgent = !!this.agent;
    this._headAgentRun = this.agent ? (this.agent.run || '__agent__') : '';
    this._mountedChips = new Map();
    this._mountedActions = new Map();
    const chipAnchor = typeof document !== 'undefined' && typeof document.createComment === 'function' ? document.createComment('pane-chips') : null;
    this._chipAnchor = chipAnchor && (typeof Node === 'undefined' || chipAnchor instanceof Node) ? chipAnchor : null;
    this._actsEl = h('div.acts');
    this.head = h('div.pane-head', this.logoEl, this.st, this.bcastHint, this.bcastBtn, this.bcastBusy, this.nameEl, this.stateChip, this.modelEl, this.permEl, this.remoteEl, this.tagEl, this.dirEl, this.gitOpEl, this.linkChip, this.stopChip, this._chipAnchor, this.cacheEl, this.usageEl, this.checkEl, this.scopeBtn, this.changeBtn, this.membersBtn,
        this._actsEl, this.moreBtn, this.closeBtn);
    this.mountPanePlugins();
    this.el = h('div.pane.pane-term', { dataset: { pane: this.key, term: this.id, ...(this.hostID ? { host: this.hostID } : {}), ...(this.ws ? { ws: this.ws } : {}) } },
      this.head, this.sshEl, this.host, this.banner);
    this.el.addEventListener('mousedown', (e) => {
      const target = e.target?.closest ? e.target : e.target?.parentElement;
      if (!target) return;
      if (target.closest('.agent-chat')) {
        if (typeof pool !== 'undefined' && typeof poolKey === 'function') pool.touch(poolKey(this.id, this.hostID));
        if (this.released && this.el?.isConnected) this.revive?.();
        const hadPane = typeof panes !== 'undefined' && panes.has(this.key);
        if (typeof onFocus === 'function') onFocus(this.key);
        if (typeof windowActive !== 'function' || windowActive(this)) {
          if (!hadPane || typeof onFocus !== 'function' || typeof this.unread !== 'function' || this.unread()) {
            this.markSeen();
          }
        }
      } else if (!target.closest(TerminalPane.FOCUS_EXEMPT)) focusNextFrame(() => this.focus(), { valid: () => this.el.isConnected });
    });
    // The capture route is the single action route for terminal HTTP links.
    // xterm's own linkifier remains responsible for hover/underline but its
    // activate callbacks are no-ops. A link mousedown in a mouse-reporting TUI
    // must not also send xterm's mouse report to the PTY.
    this.host.addEventListener('mousedown', (ev) => {
      if (ev.target.closest?.('.term-edits')) {
        this.linkDown = { x: ev.clientX, y: ev.clientY, url: this.urlAtEvent(ev) };
        return;
      }
      this.markInputSource('mouse');
      this.syncSelectMode(ev);
      if (ev.button !== 0) return;
      this.startPointerDrag(ev);
      const downUrl = this.urlAtEvent(ev);
      this.linkDown = { x: ev.clientX, y: ev.clientY, url: downUrl };
      if (this.linkGestureAllowed(ev) && downUrl && this.term?._core?.coreMouseService?.areMouseEventsActive) {
        // In a mouse-reporting TUI, stop xterm before it can send the press
        // (and before it registers its document mouseup/move reporters).
        this.suppressMouseReportsForGesture();
        ev.preventDefault();
        ev.stopImmediatePropagation();
        this.focus();
      }
    }, true);
    this.host.addEventListener('mouseup', (ev) => this.activateMouseLink(ev), true);
    // Before xterm's own mousemove (column-select cursor) sees the event.
    this.host.addEventListener('mousemove', (ev) => this.syncSelectMode(ev), true);
    this.el.addEventListener('paste', () => this.markInputSource('paste'), true);
    this.el.addEventListener('paste', (e) => this.onPaste(e), true);
    // FT69-02: ⌘C / Ctrl+C on xterm's textarea; this runs before xterm's copy.
    this.host.addEventListener('copy', (e) => {
      if (e.target.closest?.('.term-edits')) return;
      const tidy = this.tidySelection();
      if (tidy === null || !e.clipboardData) return;
      e.clipboardData.setData('text/plain', tidy);
      e.preventDefault();
      e.stopPropagation();
    }, true);
    // One pane menu for every terminal pane (v1.41 output export plus the
    // split/close actions a header-less pane has no buttons for). Command-block
    // menus stop propagation first, so their rows keep their own actions. A
    // full-screen program that tracks the mouse gets the right click itself
    // (xterm has already reported it); Shift+right-click still opens the menu.
    this.el.addEventListener('contextmenu', (e) => {
      if (!this.host.contains(e.target) || e.target.closest?.('.term-edits')) return;
      e.preventDefault();
      e.stopPropagation();
      if (this.term?._core?.coreMouseService?.areMouseEventsActive && !e.shiftKey) return;
      focusNextFrame(() => this.focus(), { valid: () => this.el.isConnected });
      openTerminalMenu(this, e.clientX, e.clientY);
    });
    this.el.addEventListener('pointerdown', () => bus.emit('terminal-will-focus', this.key), true); // v1.17: drop.js saves VS Code first
    // FT38-03: a trackpad pinch zooms every terminal font of this window
    // (WebKit gesture events; Chromium reports a pinch as wheel + ctrlKey).
    // Mac only: elsewhere Ctrl+wheel is the user's, and goes to the program.
    if (isMac) {
      let start = 0, acc = 0;
      this.host.addEventListener('gesturestart', (e) => { e.preventDefault(); start = termFontSize(); fontGesture = this; }, true);
      this.host.addEventListener('gesturechange', (e) => { e.preventDefault(); if (start) zoomTerminals(0, this, pinchSize(start, e.scale)); }, true);
      this.host.addEventListener('gestureend', (e) => { e.preventDefault(); start = 0; fontGesture = null; resizeGate.dragEnded(); }, true);
      this.host.addEventListener('wheel', (e) => {
        if (!e.ctrlKey) return;
        e.preventDefault(); e.stopImmediatePropagation();
        acc += e.deltaY;
        const steps = Math.trunc(acc / 20);
        if (!steps) return;
        acc -= steps * 20;
        zoomTerminals(0, this, termFontSize() - steps);
      }, { capture: true, passive: false });
    }
    // v1.10: in the alternate screen, wheel input goes out once per animation frame
    this.host.addEventListener('wheel', () => {
      this.markInputSource('mouse'); // a wheel report is a mouse report
      if (this.term?.buffer.active.type === 'alternate') { this.wheel.events++; this.batchInput(); }
    }, { capture: true, passive: true });
    this.cwdSoon = debounce(() => this.refreshCwd(), 600);
    this.blocks = new CommandBlocks(this); // v1.22 command blocks
    this.menu = blockMenu(this);
    this.term = null;
    this.flow = null;
    this.searchAddon = null;
    this.fit = null;
    this.unbindTermTheme = null;
    this.syncing = true;
    this.released = false;
    this.fontMeasurementPending = false;
    this.geometry = null;
    if (!lazy) this.makeTerm();
    // Managed and recognised unmanaged Agent panes get the conversation rail;
    // plain shells never do. The rail owns its own listeners and unsubscribes
    // when the pane is not on screen (IntersectionObserver + visibilitychange).
    this.rail = null;
    this.syncRail();
    // v1.43: a pane in an Argo worktree shows its initialisation state in the
    // existing banner. Polling stops when the pane is gone or setup ends.
    this.setupText = '';
    this.setupTitle = '';
    this.setupUnwatch = null;
    this.focusOutSent = false;
    this.chat = null;
    // W1: do not connect here. A workspace switch creates a pane for every
    // terminal it lists; the visible ones connect first (connectShown, or
    // ensureOpen), the hidden ones one by one in the background afterwards
    // (pumpBackground), so eight replays never compete with the one on screen.
    // v1.43: the terminal response already carries the worktree summary. No
    // per-pane status request while mounting; only a running worktree is
    // polled, and panes in the same worktree share one poller.
    this.applySetupSummary({ update: false });
    this.update();
  }
  renderSetupSummary(st, { update = true } = {}) {
    this.setupText = '';
    this.setupTitle = '';
    if (st && (st.state === 'pending' || st.state === 'running')) {
      this.setupText = `工作树初始化中…${st.portRange ? ` · 端口段 ${st.portRange}` : ''}`;
      this.setupTitle = [st.command || '', st.error || ''].filter(Boolean).join('\n');
    } else if (st && st.state === 'unknown') {
      this.setupText = st.error || '工作树初始化状态未知';
    } else if (st && st.state === 'failed') {
      this.setupText = `工作树初始化失败：${st.error || '见日志'}`;
      this.setupTitle = [st.command ? `命令：${st.command}` : '', st.exitCode !== null && st.exitCode !== undefined ? `退出码：${st.exitCode}` : '', st.error || ''].filter(Boolean).join('\n');
    }
    if (update) this.update();
  }
  applySetupSummary({ update = true } = {}) {
    this.unwatchSetup?.();
    this.unwatchSetup = null;
    if (this.released) { this.renderSetupSummary(null, { update }); return; }
    const st = this.info.setup;
    this.renderSetupSummary(st, { update });
    if (!st || (st.state !== 'pending' && st.state !== 'running')) return;
    const key = st.worktree || this.info.cwdNow || this.info.cwd;
    if (!key) return;
    this.unwatchSetup = watchSetup(key, (next) => {
      if (this.released) return;
      this.info.setup = next;
      this.renderSetupSummary(next);
      if (next && next.state !== 'pending' && next.state !== 'running') {
        this.unwatchSetup?.();
        this.unwatchSetup = null;
      }
    }, this.hostID);
  }
  makeTerm() {
    this.fontMeasurementPending = false;
    this.geometry = null;
    this.syncing = true;
    this.term = new Terminal({
      allowProposedApi: true, wordSeparator: WORD_SEPARATOR, fontFamily: fontFamilyFor(app.settings.termFontFamily), fontSize: termFontSize(), lineHeight: app.settings.termLineHeight, cursorBlink: true,
      scrollback: app.settings.termScrollback, macOptionIsMeta: optionIsMeta(), drawBoldTextInBrightColors: false, minimumContrastRatio: minContrast(), screenReaderMode: screenReader(),
      // TM-03 / FT69-03: set per gesture by syncSelectMode (term-select.js).
      macOptionClickForcesSelection: false,
      // OSC 8 links are offered as links and routed through the same validation
      // and menu as bare URLs. Unsafe schemes are rejected before any action.
      linkHandler: {
        // Hover/underline still come from xterm; action is capture-only so a
        // provider callback cannot open the same gesture twice.
        activate: () => false,
        hover: (_ev, uri) => { this.host.title = this.urlHint(uri); },
        leave: () => { this.host.title = ''; leaveImage(); },
      },
    });
    this.unbindTermTheme = bindXtermTheme(this.term);
    const term = this.term;
    // Hidden panes parse output before reveal. xterm creates its native color
    // service in open(), so open lazily before a color control reaches it.
    // Return false to keep xterm's own queries, explicit colors and resets.
    for (const osc of [4, 10, 11, 12, 104, 110, 111, 112]) {
      term.parser.registerOscHandler(osc, () => {
        if (this.term === term) this.openTerm();
        return false;
      });
    }
    this.fit = new OverlayScrollbarFitAddon();
    this.term.loadAddon(this.fit);
    this.term.loadAddon(new Unicode11Addon());
    this.term.unicode.activeVersion = '11';
    this.searchAddon = new SearchAddon({ highlightLimit: HIGHLIGHT_LIMIT }); // FT60-05
    this.term.loadAddon(this.searchAddon);
    // xterm's onData carries both human input and the terminal's automatic
    // DA/DSR/color answers.  onUserInput fires synchronously only for the
    // former (including paste and mouse-generated data), so it is the source
    // marker used by the daemon's trust guard.  Binary input is mouse
    // tracking, never an automatic text reply.
    this.inputUserPending = false;
    const coreService = this.term._core?.coreService;
    this.inputOriginSupported = !!coreService?.onUserInput;
    if (this.inputOriginSupported) {
      coreService.onUserInput(() => { this.inputUserPending = true; });
    } else {
      // Fail closed: without xterm's user-input event we cannot distinguish a
      // real keystroke/paste from an automatic DA/DSR reply. Treat every
      // onData as user input so the daemon's trust guard cancels instead of
      // guessing by bytes.
      console.error('Argo: xterm onUserInput unavailable; startup trust auto-confirm disabled');
    }
    this.term.onData((d) => {
      // Consume the input-origin marker even when this report is dropped:
      // xterm's onUserInput fires for SGR mouse reports, and leaving it set
      // would mislabel the next automatic DA/DSR reply as human input.
      const user = !this.inputOriginSupported || this.inputUserPending;
      this.inputUserPending = false;
      const source = this.inputSource || 'keyboard';
      // A click/drag on a link is an Argo gesture, not child-TUI input. Drop
      // only xterm's mouse reports for that gesture; coordinates and mode are
      // still owned by xterm for non-link areas.
      if (this.suppressMouseReports && isXtermMouseReport(d)) return;
      // Keep the underlying CLI focused while its Chat view or quick-composer
      // owns focus inside this pane ONLY on hosts that advertise
      // terminal.suggestion (older ptyd builds cannot classify reverse-video
      // first-cell dim placeholders when terminalFocus stays true).
      if (d === '\x1b[O' && (typeof document === 'undefined' || !document.hidden)
        && (this.chat?.active || this.el?.querySelector?.('.dq-composer') || (typeof document !== 'undefined' && this.el?.contains?.(document.activeElement)))
        && this.supportsSuggestionFocus()) {
        if (this.focusOutSent) this.restoreTerminalFocusReport();
        return;
      }
      if (d === '\x1b[O') this.focusOutSent = true;
      else if (d === '\x1b[I') this.focusOutSent = false;
      if (user && this.inputHold.push({ d, user, source })) return;
      this.takeInput(d, user, source);
    });
    // The parser runs this before the DA1 query that follows the probe, so the
    // answer reaches the CLI first, as its probe requires.
    // FT110-02: the shell's own directory report. ptyd answers an ended
    // terminal with its start directory, so this is what 在此重新打开 uses.
    this.term.parser.registerOscHandler(7, (data) => {
      const dir = osc7Dir(data);
      if (dir) this.oscCwd = dir;
      return false;
    });
    this.term.parser.registerOscHandler(7501, (data) => {
      const managed = !!this.agent && this.agent.engine !== 'other';
      if (answersProgramStatus(data, { live: !this.syncing, managed })) this.sendInput(enc.encode(PROGRAM_STATUS_REPLY), false);
      return true;
    });
    this.term.onBinary((d) => {
      // Classic X10/DEFAULT mouse encoding uses triggerBinaryEvent, so the
      // same gesture suppression must cover onBinary too. The marker is
      // consumed either way; non-dropped binary input keeps this pane's
      // existing human-input semantics.
      this.inputUserPending = false;
      if (this.suppressMouseReports && isXtermMouseReport(d)) return;
      const b = new Uint8Array(d.length);
      for (let i = 0; i < d.length; i++) b[i] = d.charCodeAt(i) & 255;
      this.sendInput(b, true);
    });
    // Reflow changes cell ranges even when the logical text is identical.
    // Replace old precise covers synchronously; invalidate in-flight answers.
    this.term.onResize(() => { this._linkBlockCache = null; this.mask.restart(); if (!this.syncing && !this.remoteResize) this.sendResize(); });
    this.term.registerLinkProvider({ provideLinks: (y, cb) => this.provideLinks(y, cb) });
    // MAC-01: OSC 52 is always consumed here; a query is never answered.
    this.term.parser.registerOscHandler(52, (data) => { this.onOsc52(data); return true; });
    // TM-08: one comparison per parsed write; the DOM changes only when the
    // button's state does.
    const scrolledUp = () => { const b = term.buffer.active; return b.type === 'normal' && b.viewportY < b.baseY; };
    term.onWriteParsed(() => { if (!this.syncing && scrolledUp()) this.setNewOutput(true); this.parsedVersion = (this.parsedVersion || 0) + 1; this._linkBlockCache = null; this.mask.output(); });
    // onScroll also fires for every output line; hints need the frame's final viewport.
    term.onScroll(() => {
      this.mask.scroll();
      // Viewport dispatches user scrolls synchronously while handling the
      // scrollbar. Output/resize syncs must not cancel a pending restoration.
      if (this.term === term && term._core?._viewport?._isHandlingScroll && !scrolledUp()) this.readBack = false;
      if (this.scrollStatusFrame) return;
      this.scrollStatusFrame = requestAnimationFrame(() => {
        this.scrollStatusFrame = 0;
        if (this.term !== term || this.released) return;
        const b = term.buffer.active, normal = b.type === 'normal';
        if (!normal || b.viewportY >= b.baseY) this.setNewOutput(false);
        this.setTopNote(normal && b.viewportY === 0 && b.baseY > 0 && b.length >= term.rows + term.options.scrollback);
      });
    });
    term.buffer.onBufferChange(() => { this.setNewOutput(false); this.setTopNote(false); this.parsedVersion = (this.parsedVersion || 0) + 1; this._linkBlockCache = null; this.mask.restart(); });
    // FT124-03: covers for credentials while presenting, for this xterm.
    (this.mask ||= new TermMask(this)).restart();
    // stream bytes go through the command blocks (v1.22), which interleave their marks
    this.flow = new TermFlow({
      write: (b, cb) => this.blocks.feed(b, cb),
      // The old screen's queued bytes must not land after the reset; what
      // follows is the replay for the new one.
      reset: () => {
        // 所有重建回放都保留阅读意图；gap 通知仍由 resync 单独负责。
        // 未完成回放中的空画面不能覆盖意图；只由有效 ready 消费。
        // 回看者落到新缓冲的首行，底部读者继续跟随最新输出。
        this.readBack ||= scrolledUp();
        if (this.geometry) { this.geometry.fit = null; this.geometry.remote = null; }
        termBatch.drop(this);
        // Cancel an unfinished escape sequence, then reset in parser order:
        // old bytes already handed to xterm must finish before the new replay.
        // Keep this binary so an unfinished UTF-8 character is cancelled too.
        term.write(Uint8Array.of(0x18, 0x1b, 0x63)); // CAN + RIS
        this.parsedVersion = (this.parsedVersion || 0) + 1;
        this._linkBlockCache = null;
        this.blocks.reset(); this.setNewOutput(false); this.setTopNote(false); this.mask.restart();
      },
      ack: (n) => this.sock?.sendJSON({ type: 'ack', n }),
      resize: (cols, rows) => this.resizeScreen(cols, rows),
      ended: () => { if (this.term === term && !this.released) this.refit(); },
      failed: reason => {
        if (this.term !== term || this.released) return;
        if (reason) this.syncing = false;
        this.showBanner(this.outputFailureMessage(reason));
      },
      ready: () => {
        if (this.term !== term || this.released || !this.sock?.open) return;
        this.inputGeometry().known = { cols: term.cols, rows: term.rows };
        this.syncing = false; this.refit(); bgPump();
        this.sendViewerReady();
        if (this.geometry?.waiter) this.claimOnActivity();
        const r = this.resync, readBack = this.readBack;
        this.resync = null;
        this.readBack = false;
        if (readBack) term.scrollToTop();
        this.rail?.scheduleHintCheck?.();
        if (r) this.showResync(r.dropped);
      },
    });
    this.parsedVersion = (this.parsedVersion || 0) + 1;
    this._linkBlockCache = null;
    this.released = false;
  }
  // Only a parsed current snapshot, native color service and a live reply
  // transport authorize startup. Empty replay must open xterm as well.
  sendViewerReady() {
    const v = this.viewerLaunch, socket = this.sock, term = this.term;
    if (!v || v.sent || document.hidden || this.released || this.syncing || !socket?.open || v.socket !== socket || v.generation !== socket.generation || !term) return;
    const needsDisplay = this.displaySupported && !this.chat?.active;
    // A pane launched while hidden/collapsed or before window focus cannot
    // send its display claim; keep viewer readiness pending until it can.
    if (needsDisplay && (!this.canClaimGeometry() || !this.host.offsetWidth || !this.host.offsetHeight)) return;
    const opening = this._viewerOpen;
    this._viewerOpen = true;
    try { this.openTerm(); } finally { this._viewerOpen = opening; }
    if (this.term !== term || !term.element || !this.inputOriginSupported) { this.showBanner('终端颜色应答尚未就绪，Codex未启动。'); return; }
    if (needsDisplay) {
      // openTerm mounts xterm synchronously, before the reveal frame sets
      // `opened`; startup still needs the color/geometry reply ahead of ready.
      this.sendDisplay(false, true);
      // With Web Locks viewFocus, sendView obtains focusSeq asynchronously and
      // returns false until then; sentDisplay proves the display frame went out.
      if (!this.sentDisplay) return;
    }
    this.inputQueue(true);
    v.sent = socket.sendJSON({ type: 'viewer-ready', viewer: v.proof });
  }
  setNewOutput(on) {
    if (this.newOut.hidden !== on) return;
    // FT60-02: the tooltip names the shortcut (registered after the first panes).
    if (on) { const k = shortcutOf('scrollTerminalBottom'); this.newOut.title = k ? `回到底部 (${k})` : '回到底部'; }
    this.newOut.hidden = !on;
  }
  // A user's explicit bottom action supersedes a pending replay restoration,
  // including when the replacement screen is still empty.
  scrollToBottom() {
    this.readBack = false;
    this.term?.scrollToBottom();
    this.setNewOutput(false);
  }
  setTopNote(on) { if (this.topNote.hidden === on) this.topNote.hidden = !on; }
  // A short notice in the pane's corner (FT38-03 font zoom); one at a time.
  showHint(text) {
    clearTimeout(this.hintTimer);
    if (!this.hintEl) { this.hintEl = h('div.term-hint', { role: 'status' }); this.host.append(this.hintEl); }
    if (!this.hintEl.isConnected) this.host.append(this.hintEl);
    this.hintEl.textContent = text;
    this.hintEl.hidden = false;
    this.hintTimer = setTimeout(() => { if (this.hintEl) this.hintEl.hidden = true; }, 1500);
  }
  // LRU eviction (termpool.js): free the xterm and the socket; revive() on demand
  release() {
    if (typeof usagePane !== 'undefined' && usagePane === this) closeUsagePopover();
    switchTimings.forget(this);
    this.mountGeneration = (this.mountGeneration || 0) + 1;
    // LRU 恢复会重建 xterm；把回看意图交给同一条回放完成路径。
    const b = this.term?.buffer?.active;
    if (b?.type === 'normal' && b.viewportY < b.baseY) this.readBack = true;
    this.cancelGeometryInput();
    this.cancelCwdObservation();
    cancelAnimationFrame(this.raf); this.raf = 0;
    if (this.hintTimer && typeof clearTimeout === 'function') clearTimeout(this.hintTimer);
    this.hintTimer = 0;
    if (this.resyncTimer && typeof clearTimeout === 'function') clearTimeout(this.resyncTimer);
    this.resyncTimer = 0;
    if (this.linkTimer && typeof clearTimeout === 'function') clearTimeout(this.linkTimer);
    this.linkTimer = 0;
    if (this._webglRetryTimer && typeof clearTimeout === 'function') clearTimeout(this._webglRetryTimer);
    this._webglRetryTimer = 0;
    if (this._webglStableTimer && typeof clearTimeout === 'function') clearTimeout(this._webglStableTimer);
    this._webglStableTimer = 0;
    this._webglRetries = 0;
    if (typeof checkPanes !== 'undefined') checkPanes.delete(this);
    cancelAnimationFrame(this.scrollStatusFrame); this.scrollStatusFrame = 0;
    this.inputHold.drop();
    this.endPointerDrag();
    closeTerminalSearch(this);
    closeTermHints(this);
    this.mask?.clear?.();
    this.flow?.closed();
    this.sock?.close(); this.sock = null;
    this.handoff?.close(); this.handoff = null;
    this.blocks?.reset();
    this.rail?.releaseTerm();
    this.dropWebgl();
    this._hostRect = null;
    this.fit?.setMeasuredRect?.(null);
    this.unbindTermTheme?.(); this.unbindTermTheme = null;
    this.term?.dispose(); this.term = null; this.fit = null; this.flow = null; this.searchAddon = null;
    this.opened = false; this.released = true; this._gridCache = null; this._linkBlockCache = null;
    if (!(this.chat?.active && this.chat?.visible)) this.chat?.cancelRead();
    this.unwatchSetup?.();
    this.unwatchSetup = null;
    this._observedOnce = false;
    this.host.textContent = '';
    this.setNewOutput(false);
    this.setTopNote(false);
    this.host.append(this.newOut, this.topNote);
    // After flow.closed(): a pending replay was just queued and belongs to no
    // screen any more.
    termBatch.drop(this);
    if (typeof bg !== 'undefined') {
      bg.shown.delete(this);
      if (bg.started.delete(this) && typeof bgPump === 'function') bgPump();
    }
  }
  revive() {
    if (!this.released) return;
    this.makeTerm();
    this._observedOnce = false;
    if (this.info) this.applySetupSummary?.({ update: false });
    this.connect();
  }
  get ctx() { return isFloating(this) ? floating.state.ctx : termCtx.bound(this.hostID).get(this.id); }
  get floating() { return isFloating(this); }
  get agent() { return this.info.agent || null; }
  get agentReleased() { return !!this.releasedRun; }
  set agentReleased(v) { this.releasedRun = v ? (this.releasedRun || true) : null; }
  get isAgentPane() { return !!this.agent || !!this.info?.unmanaged?.engine; }
  get bracketedMode() { return !!this.term?.modes?.bracketedPasteMode; }
  closeHints() { if (typeof closeTermHints === 'function') closeTermHints(this); }
  setBroadcastHint(on) {
    if (this.bcastHint) this.bcastHint.hidden = !on;
    (this.head || this.bcastHint?.parentElement)?.classList?.toggle('bcast-excluded', !!on);
  }
  // member: true / false while the tab broadcasts, null when the switch does not apply.
  setBroadcastMember(member) {
    if (!this.bcastBtn) return;
    this.bcastBtn.hidden = member === null;
    if (member !== null) {
      this.bcastBtn.setAttribute('aria-pressed', String(member));
      this.bcastBtn.textContent = member ? '参与广播' : '已排除';
      this.bcastBtn.title = member ? '点击让这个终端不参与本次广播' : '这个终端不接收也不发出广播；点击重新参与';
    }
    this.paintBroadcastBusy();
  }
  blocksChanged() { this.paintBroadcastBusy(); }
  paintBroadcastBusy() {
    if (!this.bcastBusy) return;
    const on = this.bcastBtn?.getAttribute('aria-pressed') === 'true' && !this.bcastBtn.hidden;
    this.bcastBusy.hidden = !(on && busyState(this.blocks?.recs) === 'busy');
  }
  // Input from this view's keyboard, paste or mouse (user), or xterm's own
  // replies, on to the terminal and any broadcast group.
  userInput(d, user = true, source = this.inputSource || 'keyboard') {
    // Typing claims this view's grid. The input queue waits for its parser
    // fence and resize send before handing the key/paste to that same socket.
    if (user) this.claimOnActivity();
    this.sendInput(enc.encode(d), user);
    // FT37-02 latency-hint.js times from here: a key held behind a ⌃V
    // (InputHold) counts from when it actually goes out.
    if (user && source === 'keyboard') bus.emit('terminal-typed', { pane: this, data: d });
    this.fanOut(d, { user, source });
    if (d.includes('\r')) { this.cwdSoon(); this.observeStartup(); }
  }
  // A dismissible note under the header (FT33-01). It floats over the
  // terminal so the PTY keeps its size; one at a time. action: {label, run}.
  showNote(text, action = null) {
    this.note?.remove();
    const close = () => { const had = this.note?.contains(document.activeElement); this.note?.remove(); this.note = null; if (had) this.focus(); };
    this.note = h('div.pane-note', { role: 'status' }, h('span', text),
      action ? h('button.btn.sm', { type: 'button', onclick: () => { close(); action.run(); } }, action.label) : null,
      h('button.btn.sm', { type: 'button', onclick: close }, '知道了'));
    this.el.append(this.note);
  }
  // The workspace summary also owns the sidebar row, including when this
  // pane is restored outside the active workspace. Terminal metadata has no
  // members; keep that absence explicit until the summary is available.
  card() { const ag = this.agent; if (!ag) return ag; const l = app.agentsByWs.bound(this.hostID).get(this.ws); if (!l) return ag; let m = l._byRun; if (!m || m._n !== l.length) { if (!Object.isExtensible(l)) return l.find((a) => a.run === ag.run) || ag; m = new Map(); for (const a of l) if (!m.has(a.run)) m.set(a.run, a); m._n = l.length; Object.defineProperty(l, '_byRun', { value: m, configurable: true, writable: true }); } return m.get(ag.run) || ag; }
  // Usage evidence: a managed card's native summary, or the native accounting
  // bound to a manually started CLI. null means unknown, never zero.
  usageOf() { return this.agent ? this.card()?.usage : this.info.unmanaged?.usage; }
  logo() { return this.agent ? cliLogo(this.agent.profile) : icon('terminal'); }
  // One xterm onData report on its way to the PTY. FT34-04: typing into an
  // Agent handed to a fork waits for a confirm (handed.js), a key held behind
  // a ⌃V (MAC-02 InputHold) included.
  takeInput(d, user, source) {
    if (user && this.agent && !isXtermMouseReport(d) && inputHold?.(this, d)) return;
    this.userInput(d, user, source);
  }
  supportsSuggestionFocus() {
    if (typeof hasCap !== 'function' || !CAP?.terminalSuggestion) return true;
    return !this.hostID || this.hostID === activeHostID()
      ? hasCap(CAP.terminalSuggestion)
      : !!hostDirectory?.()?.get?.(this.hostID)?.capabilities?.includes(CAP.terminalSuggestion);
  }
  restoreTerminalFocusReport() {
    if (!this.supportsSuggestionFocus()) return;
    if (!this.focusOutSent || !this.info?.alive) return;
    // Wait until the xterm instance exists and replay has completed before clearing focusOutSent.
    if (!this.term || this.syncing) return;
    if (!this.term._core?.coreService?.decPrivateModes?.sendFocus) {
      this.focusOutSent = false;
      return;
    }
    this.focusOutSent = false;
    this.takeInput('\x1b[I', false, 'focus');
  }
  // MAC-02: in an Agent terminal inside the Mac shell, ⌃V first asks the
  // shell whether the Mac clipboard holds an image (Claude Code's image paste
  // key). Other terminals, other keys and other shells keep xterm's ⌃V.
  onKey(e) {
    if (!isControlV(e) || !this.isAgentPane || !canAskClipboardImage()) return false;
    e.preventDefault();
    this.inputHold.decide(clipboardImage());
    return true;
  }
  // An image goes the ⌘V image way (/api/paste-image, its path typed); no
  // image sends the ⌃V byte xterm would have sent.
  settleControlV(answer) {
    if (this.released) return;
    const file = clipboardImageFile(answer?.png);
    if (file) return this.pasteImage(file);
    if (answer?.tooLarge) { toast('图片超过 10 MiB，没有粘贴', 'warn'); return; }
    if (!answer?.none) {
      const message = answer?.denied ? '未能读取剪贴板图片，请在当前 Argo 窗口重新按 Ctrl-V，或用 ⌘V 粘贴'
        : answer?.reason === 'timeout' ? '读取剪贴板图片超时，请重试，或用 ⌘V 粘贴'
        : '读取剪贴板图片失败，请重新复制图片后粘贴，或用 ⌘V 粘贴';
      toast(message, 'warn');
    }
    this.scrollToBottom();
    this.takeInput('\x16', true, 'keyboard');
  }
  // MAC-01: a program's OSC 52 clipboard write (osc52Accepted says which
  // terminal may write). Queries and clears are ignored.
  onOsc52(data) {
    const req = parseOsc52(data);
    if (req.kind === 'ignore') return;
    const tab = tabOf(this.ctx, this.key);
    const accepted = osc52Accepted({
      replaying: this.syncing,
      visible: isFloating(this) ? floating.visible(this) : visiblePane(this.key),
      focusedPane: isFloating(this) ? this.el.contains(document.activeElement) : !!tab && (tab.focus || leafKeys(tab.tree)[0]) === this.key,
      windowActive: document.hasFocus() || nativeWindowKey === true,
    });
    if (!accepted) { count('terminal.osc52Dropped'); return; }
    if (req.kind === 'tooLarge') { this.noteClipTooLarge(); return; }
    count('terminal.osc52Write');
    writeClipboardText(req.text);
  }
  // Said once per pane, at the top of the pane, without moving the terminal.
  noteClipTooLarge() {
    if (this.clipNoted) return;
    this.clipNoted = true;
    const note = h('div.pane-clip-note', { role: 'status' }, '要复制的内容超过 1 MiB，没有写入剪贴板');
    this.el.append(note);
    setTimeout(() => note.remove(), 6000);
  }
  sendInput(b, user = true) {
    // Native keys, raw paste and processed text share this acceptance point.
    // A queued user action supersedes replay restoration even without scrolling;
    // replies, empty writes and input refused by sendNow's size limit do not.
    if (user && b.length && b.length <= INPUT_MAX) this.readBack = false;
    if (user && this.wheelFrame.pending) { this.wheelFrame.push(b); return; }
    this.sendNow(b, user);
  }
  // Resolves to whether every piece was handed to the socket or written.
  sendNow(b, user = true) {
    bgNoteInput();
    if (b.length > INPUT_MAX) { toast('粘贴内容超过 8 MiB，没有发送', 'warn'); return Promise.resolve(false); }
    // The socket when it is open, else the HTTP fallback; in typing order
    // across both (PS-1, inputbatch.js orderedInput).
    // FT59-06: the pieces of one paste are one group in the queue.
    const parts = splitInput(b);
    // DA/DSR replies must be able to finish a replay while human input waits
    // for its geometry. Reuse the same bounded transport queue for replies;
    // keyboard/paste bytes retain their original FIFO.
    const queue = this.inputQueue(!user);
    return parts.length > 1 ? queue.pushAll(parts, user) : queue.push(b, user);
  }
  // One FIFO per pane for keys, linkage writes and submits (BG1-13).
  // Protocol replies have their own transport FIFO: even a reply queued
  // before a disconnect must not end up behind a later geometry wait.
  inputQueue(reply = false) {
    const key = reply ? 'replyOrder' : 'inputOrder';
    if (this[key]) return this[key];
    const hostID = this.hostID, id = this.id;
    return this[key] = orderedInput((p, u) => {
      if (this.hostID !== hostID || this.id !== id) return false;
      if (u) { this.claimOnActivity(); if (!this.geometryInputReady()) return false; }
      return !!this.sock?.open && this.sock.sendInput(p, u);
    }, async (p, u, signal) => {
      try {
        if (u && !this.geometryInputReady()) {
          const g = this.geometry;
          while (await this.waitForGeometry(g, signal)) {
            // A resize or reconnect can happen between waking the waiter and
            // this continuation. Recheck under the original queue timeout.
            if (signal.aborted || this.geometry !== g || this.released) return false;
            this.claimOnActivity();
            if (this.sock?.open && this.geometryInputReady()) return this.sock.sendInput(p, u);
          }
          return false;
        }
        await apiFor(hostID).terminalInput(id, new TextDecoder().decode(p), u, { signal });
        lostInputToastAt = 0;
        return true;
      } catch { return false; }
    }, INPUT_CHUNK, INPUT_HTTP_TIMEOUT_MS, {
      // HTTP input is not idempotent: retrying could type twice. Say it was
      // not sent (or, timed out, may not have arrived) instead of silently
      // dropping or duplicating it.
      onLost: ({ aborted }) => {
        if (Date.now() - lostInputToastAt < 5000) return;
        lostInputToastAt = Date.now();
        toast(aborted ? '终端输入请求超时，刚才的输入可能没有送达；请检查后再输入' : '连接中断，刚才的输入没有发送；恢复后请重新输入', 'err');
      },
      // FT59-06: a split paste stops at the refused piece; say how much of it
      // the terminal really got.
      onCut: ({ sent, total, aborted }) => {
        lostInputToastAt = Date.now();
        const why = aborted ? '终端输入请求超时' : '连接中断';
        toast(sent ? `${why}，粘贴只发出了前 ${fmtBytes(sent)} / 共 ${fmtBytes(total)}，其余没有发送` : `${why}，粘贴没有发送（共 ${fmtBytes(total)}）`, 'err');
      },
    });
  }
  // OR-8: a wheel notch in an alternate-screen program opens a frame; all
  // input until the next animation frame (the wheel's arrows or mouse
  // reports and any key typed meanwhile, in order) goes out as one message.
  batchInput() { if (!this.wheelFrame.pending) this.wheelFrame.push(new Uint8Array(0)); }
  // A DOM gesture that xterm will turn into input. Cleared after the task so
  // the onData it caused sees it and a later keystroke does not.
  markInputSource(source) {
    this.inputSource = source;
    queueMicrotask(() => { if (this.inputSource === source) this.inputSource = null; });
  }
  // xterm attaches its drag listeners to the document, so a mouse report of a
  // drag arrives outside this pane's element. Track the gesture while a
  // button is down to keep marking it as mouse input.
  startPointerDrag(down) {
    this.endPointerDrag();
    this.pointerHeld = true;
    const term = this.term, selection = term?._core?._selectionService;
    const selecting = !!this.host.querySelector('.xterm-screen')?.contains(down.target) && selection && (!term._core.coreMouseService.areMouseEventsActive || selection.shouldForceSelection(down));
    this.pointerSelecting = selecting;
    const before = JSON.stringify(term?.getSelectionPosition());
    let moved = false;
    this.pointerMove = (ev) => {
      if (!(ev.buttons & 1)) { this.endPointerDrag(); return; }
      moved ||= Math.abs(ev.clientX - down.clientX) > 2 || Math.abs(ev.clientY - down.clientY) > 2;
      this.markInputSource('mouse');
    };
    this.pointerUp = (ev) => {
      if (ev.button !== 0) return;
      this.markInputSource('mouse');
      const inside = !!ev.target && this.host.contains(ev.target);
      const targetEl = ev.target?.nodeType === 1 ? ev.target : ev.target?.parentElement;
      const otherPane = targetEl?.closest?.('.pane');
      const inOtherPane = !!(otherPane && otherPane !== this.el);
      const copy = !inOtherPane && selecting && term.hasSelection() && (moved || down.detail > 1 || before !== JSON.stringify(term.getSelectionPosition()));
      this.endPointerDrag(!inside);
      // Still in the release's trusted gesture: WebKit requires this for clipboard writes.
      if (copy && app.settings.termCopyOnSelect) this.copyOnSelect();
    };
    document.addEventListener('mousemove', this.pointerMove, true);
    document.addEventListener('mouseup', this.pointerUp, true);
    if (selecting) {
      this.pointerCancel = () => this.endPointerDrag();
      this.pointerFocus = (ev) => { if (!this.el.contains(ev.target)) this.endPointerDrag(); };
      this.pointerDown = (ev) => { if (!this.host.contains(ev.target)) this.endPointerDrag(); };
      document.addEventListener('mousedown', this.pointerDown, true);
      document.addEventListener('focusin', this.pointerFocus, true);
      document.addEventListener('pointercancel', this.pointerCancel, true);
      window.addEventListener('blur', this.pointerCancel);
    }
  }
  endPointerDrag(cancelSelection = true) {
    // The pinned xterm has no public cancel-drag API. Detach its document listeners
    // and autoscroll timer without clearing the user's existing selection.
    if (this.pointerSelecting && cancelSelection) this.term?._core?._selectionService?._removeMouseDownListeners();
    this.pointerHeld = false;
    this.pointerSelecting = false;
    if (this.pointerMove) document.removeEventListener('mousemove', this.pointerMove, true);
    if (this.pointerUp) document.removeEventListener('mouseup', this.pointerUp, true);
    if (this.pointerDown) document.removeEventListener('mousedown', this.pointerDown, true);
    if (this.pointerFocus) document.removeEventListener('focusin', this.pointerFocus, true);
    if (this.pointerCancel) {
      document.removeEventListener('pointercancel', this.pointerCancel, true);
      window.removeEventListener('blur', this.pointerCancel);
    }
    this.pointerMove = null;
    this.pointerUp = null;
    this.pointerDown = null;
    this.pointerFocus = null;
    this.pointerCancel = null;
  }
  // The tab and the panes that get a copy of this pane's input; none for an
  // Agent pane or a tab without broadcast.
  broadcastTargets() {
    if (!broadcasts.size || isFloating(this) || this.isAgentPane) return TerminalPane.NO_BROADCAST;
    const tab = tabOf(this.ctx, this.key);
    if (!tab || !broadcasts.has(tab.id)) return TerminalPane.NO_BROADCAST;
    return { tab, targets: selectBroadcastTargets(allTabInfos(tab), this.key).map((d) => panes.get(d.key)).filter(Boolean) };
  }
  // Copy keyboard/paste input to the tab's other plain shells (v1.37). The
  // source pane has already sent its own copy; this only fans out.
  fanOut(text, { user = true, source = 'keyboard' } = {}) {
    if (!user) return;
    const { tab, targets } = this.broadcastTargets();
    if (!targets.length) return;
    const kind = classifyInput(text, { user, source });
    if (!broadcastable(kind)) return;
    // `to`: a held Enter/paste goes out later, only to these (guardBroadcastEnter).
    const deliver = (sends, to = null) => {
      for (const [t, payload, bytes] of sends) {
        if (to && !to.includes(t)) continue;
        t.sendInput(bytes, true);
        t.afterBroadcastInput(payload);
      }
    };
    const sends = [];
    let count = 0;
    if (kind === 'paste') {
      for (const t of targets) {
        const payload = pasteForTarget(text, t);
        if (!payload.length) continue;
        const bytes = enc.encode(payload);
        if (bytes.length > INPUT_MAX) continue; // the source already reported the refusal
        sends.push([t, payload, bytes]);
      }
      count = sends.filter(([, payload]) => pasteRunsLines(payload)).length;
    } else {
      const bytes = enc.encode(text);
      if (bytes.length > INPUT_MAX) return; // the source already reported the refusal
      for (const t of targets) sends.push([t, text, bytes]);
      if (text.includes('\r')) { count = sends.length; noteBusyEnter(tab, targets); }
    }
    if (count && guardBroadcastEnter(tab, this, sends, count, deliver)) return;
    deliver(sends);
  }
  afterBroadcastInput(text) {
    if (!/[\r\n]/.test(text)) return;
    this.cwdSoon();
    this.observeStartup();
  }
  connect() {
    if (this.sock) return; // already connected (or waiting to reconnect); never two streams for one pane
    if (!this.term && !this.released) this.makeTerm();
    if (!this.term) return;
    // N8: a terminal this page just created comes with its first socket open.
    const adopt = this.handoff;
    this.handoff = null;
    this.sock = new LiveSocket(() => terminalIoPath(this.id, this.flow?.since(), this.flow?.sinceEpoch()), {
      client: clientFor(this.hostID),
      core: true,
      adopt,
      onOpen: () => {
        this.viewFocus = terminalFocus;
        this.viewClaim = null;
        this.viewerLaunch = null;
        this.displaySupported = false;
        this.sentDisplay = null;
        this.syncing = true;
        this._hasSnapshot = false;
        this.showBanner(null);
        this.flow?.open();
        this.update();
      },
      onBinary: (b) => { const st = termStat(this.id, this.hostID); st.msgs++; st.bytes += b.byteLength; bgNoteOutput(this); if (!this.syncing && b.byteLength) floating?.noteOutput(this); this.flow?.data(b); },
      onText: (m) => {
        termStat(this.id, this.hostID).msgs++;
        if (m.type === 'snapshot') {
          this.displaySupported = !!m.displaySupported;
          this.viewerLaunch = m.viewer ? { proof: m.viewer, socket: this.sock, generation: this.sock.generation, sent: false } : null;
          this.syncing = true;
          if (!this.flow?.snapshot(m)) {
            this.syncing = false;
            this.showBanner('终端服务不支持尺寸回放，请使用配套版本的 Argo / ptyd 后重新连接。');
            this.sock.close();
            return;
          }
          this._hasSnapshot = true;
          this.blocks.onSnapshot(m); // flow first: it may reset the view and blocks
          this.updateSshDrop();
          if (this.el?.offsetParent) firstTerminalPaint.open(); // a visible terminal has its first screen
        }
        else if (m.type === 'viewer-request') { this.viewerLaunch = { proof: m.viewer, socket: this.sock, generation: this.sock.generation, sent: false }; this.sendViewerReady(); }
        else if (m.type === 'viewer-started') { this.viewerLaunch = null; this.info.awaitingViewer = false; this.showBanner(null); if (this.chat?.active) this.chat.onLifecycleChange?.(); }
        else if (m.type === 'resize') this.resizeScreen(m.cols, m.rows);
        else if (m.type === 'output-end') {
          if (this.flow?.outputEndSupported) this.flow.end(m.end);
        }
        else if (m.type === 'output-error') this.flow?.fail(m.reason || 'invalid-boundary');
        else if (m.type === 'gap') { // a fresh snapshot follows on the same stream (FT60-03: said once replayed)
          this.resync = { dropped: (this.resync?.dropped || 0) + (Number(m.dropped) || 0) };
          this.flow?.gap();
        }
        else if (m.type === 'block' && m.block) { this.blocks.onBlock(m.block); this.updateSshDrop(); } // v1.22 command blocks
        else if (m.type === 'title' && typeof m.title === 'string') noteTitle(this, m.title);
        else if (m.type === 'agent-attached') this.onAgentAttached(m);
        else if (m.type === 'agent-released') this.onAgentReleased(m);
        else if (m.type === 'exit') {
          const hadManual = unmanagedSignature(this.info.unmanaged) !== '';
          this.exited = true;
          this.refreshing?.abort();
          this.refreshing = null;
          this.info.alive = false; this.info.awaitingViewer = false; this.info.exitCode = m.code;
          // Preserve this.syncing while snapshot replay bytes are still queued in xterm;
          // TermFlow's parser-ordered ready() clears it once replay finishes. Clear
          // immediately only on an exit-only stream with no snapshot in flight.
          if (!this._hasSnapshot) this.syncing = false;
          this.searchAddon?.clearDecorations();
          // Keep the last proof of a manual CLI for the reopen record: an
          // exited unmanaged Agent can still be resumed by its native session.
          this.info.unmanagedExited = this.info.unmanaged || this.info.unmanagedExited;
          this.info.unmanaged = undefined;
          this.update(); renderTabs();
          this.chat?.onLifecycleChange?.();
          reconcileBroadcast(tabOf(this.ctx, this.key));
          if (typeof syncRemotePoller === 'function') syncRemotePoller();
          // A manual CLI's terminal has no server-side agent event; the count
          // must drop now, not at the next unrelated render.
          if (hadManual) bus.emit('terminals-changed');
          bus.emit('terminal-ended');
        }
      },
      onState: (s, info = {}) => {
        // A stream that failed or stopped no longer holds a background slot.
        if (s !== 'connecting' && s !== 'open') bgPump();
        // OR-11: a lost link is never shown as 「已退出」. The terminal keeps
        // its server-side process; only an explicit exit/close ends it. The
        // link notice is a header marker now, so it never covers output.
        if (s === 'retry' || s === 'exhausted' || s === 'waiting-host') this.flow?.closed();
        if (s === 'retry' || s === 'exhausted' || s === 'waiting-host' || s === 'connecting') this.linkInfo = info;
        else this.linkInfo = {};
        if (s === 'gone') {
          this.gone = true;
          this.refreshing?.abort();
          this.refreshing = null;
          this.info.alive = false;
          this.info.awaitingViewer = false;
          this.info.unmanagedExited = this.info.unmanaged || this.info.unmanagedExited;
          this.info.unmanaged = undefined;
          this.syncRail?.();
          this.linkInfo = {};
          this.refreshLinkNotice();
          this.showBanner('终端已不存在', true);
          this.chat?.onLifecycleChange?.();
          if (typeof syncRemotePoller === 'function') syncRemotePoller();
          bus.emit('terminal-ended');
          const mounted = typeof panes !== 'undefined' ? (typeof panes.bound === 'function' ? panes.bound(this.hostID) : panes) : null;
          if (mounted && mounted.get(this.key) !== this && (typeof isFloating !== 'function' || !isFloating(this))) {
            const v = typeof visited !== 'undefined' ? (typeof visited.bound === 'function' ? visited.bound(this.hostID) : visited) : null;
            const cached = v?.get?.(this.ws);
            if (Array.isArray(cached)) {
              const next = cached.filter((t) => t.id !== this.id);
              if (next.length) v.set(this.ws, next); else v.delete(this.ws);
            }
            this.dispose({ closed: true });
          }
          return;
        }
        this.refreshLinkNotice();
      },
    });
  }
  // Writes into xterm's queue: bytes (cb after they are parsed), or a
  // command-block mark (cmdblocks.js), a function that runs after the bytes
  // written before it. Flow control is TermFlow's (acks), not done here.
  //
  // perf_storm: the call only queues. termbatch.js hands the queue to xterm
  // once per frame for a pane that is not on screen, and in the next task for
  // the pane the user is looking at (its echo must not wait for a frame).
  write(x, cb) {
    if (!this.term) return;
    this.writeVersion = (this.writeVersion || 0) + 1;
    termBatch.push(this, x, cb);
  }
  writeStream(b, cb) {
    if (!this.term) return;
    const st = termStat(this.id, this.hostID);
    st.writes++; st.writeBytes += b.length;
    this.term.write(b, cb);
  }
  writeOp(fn, cb) {
    if (!this.term) return;
    this.term.write('', () => { fn(); cb?.(); });
  }
  isOnScreen() { return !this.released && !this.chat?.active && (isFloating(this) ? floating.visible(this) : visiblePane(this.key)); }
  // The pane was revealed: its queued output is part of the screen the user
  // is switching to, so write it before anything the reveal enqueues next.
  flushOutbox() { termBatch.flushOwner(this); }
  // Resize in the parser queue between bytes from the old/new PTY sizes.
  // A replayed resize changes only xterm; it must never resize the PTY back.
  resizeScreen(cols, rows) {
    // A resumed connection keeps the queued bytes, including bytes on either
    // side of this resize. Only a screen reset may invalidate their geometry.
    const flow = this.flow, screenEpoch = flow.screenEpoch, term = this.term;
    const g = this.inputGeometry(), remote = {};
    g.remote = remote;
    this.write(() => {
      if (this.flow !== flow || flow.screenEpoch !== screenEpoch) return;
      if (g.remote === remote) g.remote = null;
      this.remoteResize = true;
      try { term.resize(cols, rows); } finally { this.remoteResize = false; }
      g.known = { cols, rows };
      if (g.waiter) { this.claimOnActivity(); g.waiter?.check(); }
    });
  }
  outputFailureMessage(reason = this.flow?.outputFailure) {
    const message = {
      'history-unavailable': '终端历史没有安全回放起点，无法恢复画面。',
      'read-failed': '终端输出读取失败，历史尺寸适配已暂停。',
      'aborted': '终端输出读取已中断，历史尺寸适配已暂停。',
    };
    return reason ? (message[reason] || '终端输出完成边界无效，历史尺寸适配已暂停。') : null;
  }
  showBanner(text, exit = false) {
    // Process metadata refreshes and connection notices cannot erase an
    // unresolved output failure. Only fresh replay clears its screen state.
    text = this.outputFailureMessage() || text;
    // An old ptyd cannot hand an exited Agent back to a shell in place. Keep
    // that Agent's history and offer an ordinary terminal beside it instead.
    // An update() repainting the same banner
    // keeps its buttons (and the keyboard focus on them).
    const actions = exit && !this.agent;
    const agentShell = exit && canOpenExitedAgentShell(this);
    const sig = text ? `${text}\u0000${actions}\u0000${agentShell}` : '';
    if (sig && sig === this.bannerSig && !this.banner.hidden) return;
    this.bannerSig = sig;
    this.banner.hidden = !text;
    this.banner.textContent = text || '';
    this.banner.title = '';
    this.banner.classList.remove('setup');
    this.banner.classList.toggle('exit', exit);
    if (actions || agentShell) {
      this.banner.setAttribute('role', 'group');
      this.banner.setAttribute('aria-label', `${text}；${agentShell ? '按 Enter 打开同目录终端，原 Agent 记录保留' : '按 Enter 在此重新打开'}`);
      this.banner.tabIndex = 0;
      this.banner.append(
        agentShell
          ? h('button.btn.sm.pane-agent-shell', { type: 'button', title: '新标签打开同目录的普通 shell，保留这个 Agent 的标签、输出和记录', onclick: () => openExitedAgentShell(this) }, '打开同目录终端')
          : h('button.btn.sm.pane-reopen', { type: 'button', title: '在这个窗格、退出时的目录里新开一个终端，旧输出留在上方', onclick: () => reopenHere(this) }, '在此重新打开'),
        h('button.btn.sm', { type: 'button', onclick: () => (typeof isFloating === 'function' && isFloating(this) && panes.get(this.key) !== this ? closeFloatingPane(this) : closePane(this.key)) }, '关闭'));
    } else {
      this.banner.setAttribute('role', 'status');
      this.banner.removeAttribute('aria-label');
      this.banner.removeAttribute('tabindex');
    }
  }
  // FT110-02: the ended shell's last output, read-only above the new one,
  // until the user closes it (not kept across a reload).
  showPrev({ text, cut }, code) {
    this.prevEl?.remove();
    this.prevEl = null;
    if (!text) return;
    const close = h('button.icon-btn', { type: 'button', 'aria-label': '关闭上次输出', title: '关闭上次输出',
      onclick: () => { this.prevEl?.remove(); this.prevEl = null; this.refit(); this.focus(); } }, icon('x'));
    const pre = h('pre', { tabindex: '0' }, text);
    this.prevEl = h('section.pane-prev', { 'aria-label': '上次输出' },
      h('div.pane-prev-head', h('span', `上次输出${code !== null && code !== undefined ? `（进程已退出，代码 ${code}）` : ''}${cut ? ` · 只保留最后 ${PREV_LINES} 行` : ''}`), close),
      pre);
    this.el.insertBefore(this.prevEl, this.host);
    pre.scrollTop = pre.scrollHeight;
    this.refit();
  }
  // The header marker replaces the floating unknown banner. Transient link
  // loss waits LINK_NOTICE_DELAY_MS so a one-second jitter does not flash;
  // exhausted (the user must act) is immediate.
  refreshLinkNotice() {
    const notice = linkNotice({
      socket: this.sock?.state || 'idle',
      everOpened: !!this.sock?.everOpened,
      info: this.linkInfo,
      unknown: linkUnknown(this.hostID),
      exhausted: linkExhausted(this.hostID),
      nativeMessage: linkDetail(this.hostID).message || '',
    });
    const gate = this.linkGate.update(notice);
    clearTimeout(this.linkTimer); this.linkTimer = 0;
    if (gate.show) { this.renderLinkNotice(notice); return; }
    if (gate.dueAt) {
      this.linkTimer = setTimeout(() => { this.linkTimer = 0; this.refreshLinkNotice(); }, Math.max(0, gate.dueAt - Date.now()));
      // An already-visible marker keeps speaking while the outage continues.
      if (this.linkCurrent && this.linkCurrent.kind !== 'resync') this.renderLinkNotice(notice);
      else this.renderLinkNotice(this.resyncNote);
      return;
    }
    this.renderLinkNotice(this.resyncNote);
  }
  // FT60-03: 「已重新同步」 where the link marker goes, for 10 s, and once in
  // the pane's live region.
  showResync(dropped) {
    const notice = resyncNotice(dropped);
    this.resyncNote = notice;
    clearTimeout(this.resyncTimer);
    this.resyncTimer = setTimeout(() => { this.resyncTimer = 0; this.resyncNote = null; this.refreshLinkNotice(); }, RESYNC_NOTICE_MS);
    this.refreshLinkNotice();
    this.blocks.live.textContent = notice.title;
  }
  renderLinkNotice(notice) {
    const was = this.linkCurrent;
    const next = notice || null;
    if ((!was && !next) || (was && next && was.kind === next.kind && was.short === next.short && was.title === next.title)) return;
    this.linkCurrent = next;
    // A header-less pane (a lone plain shell, an information-free split) has
    // its marker carried by the tab instead (renderTabs).
    renderTabs();
    if (!next) {
      this.linkChip.hidden = true;
      this.linkChip.textContent = '';
      this.linkChip.title = '';
      this.linkChip.removeAttribute('aria-label');
      this.linkChip.classList.remove('clickable');
      delete this.linkChip.dataset.kind;
      this.linkChip.setAttribute('role', 'status');
      this.linkChip.tabIndex = -1;
      return;
    }
    this.linkChip.hidden = false;
    this.linkChip.textContent = next.short;
    this.linkChip.dataset.kind = next.kind; // colour only: unknown/waiting-host grey, retry warn, exhausted red
    this.linkChip.title = next.title;
    this.linkChip.setAttribute('aria-label', next.title);
    const clickable = next.kind === 'exhausted';
    this.linkChip.classList.toggle('clickable', clickable);
    this.linkChip.setAttribute('role', clickable ? 'button' : 'status');
    this.linkChip.tabIndex = clickable ? 0 : -1;
  }
  // working|waiting|error|done|interrupted|idle for agents, 'unknown' while the
  // link to the dev machine is unknown, 'exited', or null for a live shell
  status() {
    if (linkUnknown(this.hostID)) return 'unknown';
    if (!this.info.alive) return 'exited';
    if (this.agent) return typeof agentDisplayStatus === 'function' ? agentDisplayStatus(this.card()) : uiStatus(this.card());
    // v1.21: a hand-started CLI has a generic terminal state; a plain shell
    // has none (null) and never shows a status dot.
    return this.info.unmanaged?.engine
      ? (typeof unmanagedDisplayStatus === 'function' ? unmanagedDisplayStatus(this.info.unmanaged) : (this.info.unmanaged.state || 'unknown'))
      : null;
  }
  attention() { return this.agent && this.info.alive ? attention(this.card()) : -1; }
  // FT66-01: what this pane's keyboard reaches when it is another machine.
  remote() { return !this.agent && this.info.alive ? remoteMark(this.info.remote) : null; }
  unread() {
    if (this.agent) {
      const c = this.card();
      return isUnread(c) || (!!c && c.unread === true && c.state !== 'working');
    }
    return !!this.cmdNews || this.info.unmanaged?.unread === true;
  }
  markSeen() { if (this.unread()) markSeen(this); }
  syncRail() {
    const engine = this.info.unmanaged?.engine;
    const eligible = !this.released && (!!this.agent || (!this.exited && this.info.alive !== false && (engine === 'claude' || engine === 'codex')));
    if (!eligible) {
      if (this.rail) {
        this.rail.dispose();
        this.rail = null;
      }
      return;
    }
    if (!this.rail) {
      if (typeof AgentRail === 'function') this.rail = new AgentRail(this);
    } else {
      this.rail.syncSource?.();
    }
  }
  // Keep the live usage popover and path on a single pair of controls.
  // The session footer owns them only while it is visible.
  placeChatDetails(chat) {
    if (chat) {
      this.dirEl.hidden = false;
      chat.metaPath.append(this.dirEl);
      chat.metaStats.before(this.usageEl);
    } else if (this.dirEl.parentNode !== this.head) {
      this.gitOpEl.before(this.dirEl);
      this.checkEl.before(this.usageEl);
    }
  }
  label() {
    const a = this.agent && this.card();
    // A managed Agent is named by the Agent (rename goes to /api/agents), so
    // its launch-time terminal title is never a second name. The server always
    // projects a non-empty title (manual or automatic).
    if (this.agent) return a?.title || this.info.title || basename(this.info.cwd);
    // A plain terminal (including a manually started CLI) uses the same title
    // as the sidebar: a user rename (`pinned`) first, then the native session
    // title, then the terminal title. One Agent never shows two names.
    if (this.info.unmanaged?.engine) return unmanagedTitle(this.info);
    if (this.info.pinned && this.info.title) return this.info.title;
    return this.info.unmanaged?.title || this.info.title || basename(this.info.cwd);
  }
  update() {
    const dedupe = arguments[0]?.dedupe !== false;
    this.syncRail?.();
    this.syncEdits();
    const chatEngine = this.agent?.engine || this.info?.unmanaged?.engine || (this.info?.alive === false ? this.info?.unmanagedExited?.engine : '');
    if (!this.chat && typeof AgentChat === 'function' && (chatEngine === 'claude' || chatEngine === 'codex')) {
      this.chat = new AgentChat(this, syncChatFeed);
    }
    this.chat?.update();
    const st = this.status();
    // A manual CLI in a plain terminal is named by its engine, like a managed
    // Agent is named by its profile; otherwise the header names the shell.
    const um = !this.agent && this.info.alive && this.info.unmanaged;
    const background = (st === 'done' || st === 'interrupted') && this.card()?.backgroundCommands > 0;
    const umBackground = !!um && st === 'done' && um.backgroundCommands > 0;
    const unreadDone = st === 'done' && !!this.unread?.();
    const indicator = (background || umBackground) ? 'background' : unreadDone ? 'unread-done' : st;
    const stKey = `${st || ''}\0${indicator || ''}`;
    if (this._stIndicatorKey !== stKey) {
      this._stIndicatorKey = stKey;
      const extra = indicator === 'unread-done' ? ' unread-done' : indicator === 'background' ? ' background' : '';
      this.st.className = 'st sm ' + (indicator ? stClass(indicator) : '') + (indicator ? extra : '');
      this.st.hidden = !st;
      patchChildren(this.st, stIcon(indicator).map((node) => stamp(node)));
    }
    const logoKey = um ? `um:${um.name || ''}:${um.engine || ''}` : this.agent ? `ag:${this.agent.profile || ''}` : 'term';
    if (this._paneLogoKey !== logoKey) {
      this._paneLogoKey = logoKey;
      patchChildren(this.logoEl, [stamp(um ? cliLogo(um.name || um.engine, um.engine) : this.logo())]);
      if (this.chat) this.chat.modelLogo.replaceChildren(cliLogo(um?.name || this.agent?.profile || chatEngine, chatEngine));
    }
    // herdr: the pane header names the program (agent CLI or shell); the tab carries the title
    setText(this.nameEl, this.agent ? cliLabel(this.agent.profile) : um ? cliLabel(um.name || um.engine) : basename(this.info.command?.[0] || 'shell'));
    const nameTitle = [this.label(), ...terminalCreatorLines(this.info)].join('\n');
    if (this.nameEl.title !== nameTitle) this.nameEl.title = nameTitle;
    const chip = this.agent && st !== 'unknown' ? paneStateChip(this.card(), this.info.alive) : null;
    const chipHidden = !chip;
    if (this.stateChip.hidden !== chipHidden) this.stateChip.hidden = chipHidden;
    const chipKind = chip?.kind || '';
    if (this.stateChip.dataset.kind !== chipKind) this.stateChip.dataset.kind = chipKind;
    setText(this.stateChip, chip?.text || '');
    const chipTitle = chip ? `${chip.title}\n点击查看会话信息` : '';
    if (this.stateChip.title !== chipTitle) this.stateChip.title = chipTitle;
    const chipAria = chip ? `${chip.title}，查看会话信息` : '查看 Agent 状态详情';
    if (this.stateChip.getAttribute?.('aria-label') !== chipAria) this.stateChip.setAttribute('aria-label', chipAria);
    // A plain shell alone in its tab needs no header (the tab names it); agents and
    // manual CLIs (including exited ones whose chat transcript remains browsable)
    // keep theirs for usage, review, and pane-head chat controls.
    const exitedEngine = this.info?.alive === false ? this.info?.unmanagedExited?.engine : '';
    const hasChat = !!(this.chat && !this.chat.toggle?.hidden) || exitedEngine === 'claude' || exitedEngine === 'codex';
    this.el.classList.toggle('pane-rich', !!this.agent || !!um || hasChat);
    // v1.10: an agent CLI typed by hand in a plain terminal (loomd: terminal.unmanaged)
    const handed = !um && this.card()?.handedTo;
    const tagHidden = !um && !background && !handed;
    if (this.tagEl.hidden !== tagHidden) this.tagEl.hidden = tagHidden;
    this.tagEl.classList.toggle('background-state', !!background);
    this.tagEl.classList.toggle('handed-state', !!handed);
    if (handed) {
      setText(this.tagEl, `${handedText(handed)} · 发消息前会先确认`);
      const t = `${handedText(handed)}，再给它发消息前会先确认`;
      if (this.tagEl.title !== t) this.tagEl.title = t;
    }
    if (background) {
      setText(this.tagEl, `后台 ${this.card().backgroundCommands}`);
      const t = stateLabel(this.card()) + '：点开看是哪些命令、跑了多久、最近输出';
      if (this.tagEl.title !== t) this.tagEl.title = t;
    }
    // FT120-01: the tag opens the list while it shows background commands.
    if (um) {
      setText(this.tagEl, um.stateText ? `未托管 · ${um.stateText}` : '未托管 Agent');
      const native = um.title || (um.session?.id ? `会话 ${um.session.id.slice(0, 8)}` : '');
      const detail = um.session
        ? `已绑定原生${native ? '会话：' + native : '会话'}，${um.usage ? '用量可读' : '用量未知'}`
        : '原生会话与用量未知';
      const source = um.session && um.state ? '原生记录与终端信号' : '终端信号';
      const ask = askText(um.ask);
      const umTitle = `${cliLabel(um.name || um.engine)} 手动启动。${detail}${um.stateText ? `。状态：${um.stateText}（${source}）` : ''}。${ask ? '\n' + ask : ''}\n点击可转为托管`;
      if (this.tagEl.title !== umTitle) this.tagEl.title = umTitle;
      if (this.tagEl.getAttribute?.('role') !== 'button') this.tagEl.setAttribute('role', 'button');
      if (this.tagEl.tabIndex !== 0) this.tagEl.tabIndex = 0;
      if (this.tagEl.getAttribute?.('aria-haspopup') !== 'menu') this.tagEl.setAttribute('aria-haspopup', 'menu');
      const name = cliLabel(um.name || um.engine);
      if (takeoverWhenIdle(this.takeoverArmed, um)) {
        this.takeoverArmed = false;
        this.takeoverToast = toast(`${name} 停下了，可以转为托管`, '', { action: { label: '转为托管', run: () => takeOver(this) } });
      } else if (!this.chat?.active && takeoverHint(um, takeoverHinted, app.settings.takeoverHint !== false)) {
        this.takeoverToast = toast(`${name} 是在终端里手动启动的，可以交给 Argo 托管（续接同一个会话）`, '', { action: { label: '转为托管', run: () => takeOver(this) } });
      }
    } else {
      if (background) {
        if (this.tagEl.getAttribute?.('role') !== 'button') this.tagEl.setAttribute('role', 'button');
        if (this.tagEl.tabIndex !== 0) this.tagEl.tabIndex = 0;
      } else {
        if (!this.tagEl.hasAttribute || this.tagEl.hasAttribute('role')) this.tagEl.removeAttribute('role');
        if (!this.tagEl.hasAttribute || this.tagEl.hasAttribute('tabindex')) this.tagEl.removeAttribute('tabindex');
      }
      if (!this.tagEl.hasAttribute || this.tagEl.hasAttribute('aria-haspopup')) this.tagEl.removeAttribute('aria-haspopup');
      this.takeoverArmed = false;
      this.takeoverToast?.remove();
    }
    const rm = this.remote();
    const rmHidden = !rm;
    if (this.remoteEl.hidden !== rmHidden) this.remoteEl.hidden = rmHidden;
    setText(this.remoteEl, rm?.short || '');
    const rmTitle = rm?.title || '';
    if (this.remoteEl.title !== rmTitle) this.remoteEl.title = rmTitle;
    const dir = this.info.cwdNow || this.info.cwd;
    setText(this.dirEl, shortPath(dir));
    if (this.dirEl.title !== dir) this.dirEl.title = dir;
    if (this.scopeBtn && app.ws?.id === this.ws && hostFocused(this.hostID)) {
      const name = app.ws.name;
      const scope = name === 'default' ? startProjectName() || name : name;
      setText(this.scopeBtn, scope);
      const title = (scope === name ? name : `${scope} / ${name}`) + ' · 切换工作区';
      if (this.scopeBtn.title !== title) this.scopeBtn.title = title;
    }
    this.updateGitOp();
    this.updateAgentInfo();
    if (dedupe) {
      const view = this.el.closest('.term-tabview');
      if (view?._tab) dedupeHeads(view._tab);
    }
    const paneAria = `${this.agent ? cliLabel(this.agent.profile) + ' Agent' : um ? cliLabel(um.name || um.engine) + '（未托管 Agent）' : '终端'}：${this.label()}，${shortPath(dir)}${this.permEl.hidden ? '' : '，权限' + this.permEl.textContent}${st === 'unknown' ? '，状态未知' : ''}`;
    if (this.el.getAttribute?.('aria-label') !== paneAria) this.el.setAttribute('aria-label', paneAria);
    this.refreshLinkNotice();
    this.updateSshDrop();
    // While the native link is unknown the header marker carries the outage;
    // do not turn a stale terminal record into 「已退出」 or replace a setup hint.
    if (linkUnknown(this.hostID)) return;
    if (this.gone) this.showBanner('终端已不存在', true);
    else if (!this.info.alive) this.showBanner(`进程已退出${this.info.exitCode !== null && this.info.exitCode !== undefined ? `（代码 ${this.info.exitCode}）` : ''}`, true);
    else if (this.setupText) { this.showBanner(this.setupText); this.banner.title = this.setupTitle; this.banner.classList.add('setup'); }
    else if (this.banner.classList.contains('setup')) {
      // Do not erase a setup hint on an unrelated re-render while the terminal
      // socket is still retrying or has stopped after 3/3.
      const down = this.sock && ['retry', 'exhausted', 'waiting-host', 'connecting'].includes(this.sock.state);
      if (!down) this.showBanner(null);
    }
  }
  // The operation badge of the repository holding this pane's directory.
  // Rebuilt only when its text changes; true when it did.
  updateGitOp() {
    if (!hostFocused(this.hostID) || (this.ws && this.ws !== app.wsId)) {
      if (!this.gitOpKey) return false;
      this.gitOpKey = '';
      this.gitOpEl.replaceChildren();
      this.gitOpEl.hidden = true;
      return true;
    }
    const ctx = contextOf(app.ws, this.info.cwdNow || this.info.cwd || '');
    const root = ctx ? ctx.slice('root:'.length) : '';
    const op = root ? app.git.get(root)?.op : null;
    const key = op ? root + '\0' + opText(op) : '';
    if (key === this.gitOpKey) return false;
    this.gitOpKey = key;
    this.gitOpEl.replaceChildren(...(op ? [gitOpBadge([root], { run: this.agent?.run || (this.isAgentPane ? targetKey({ terminal: this.id }) : null) })] : []));
    this.gitOpEl.hidden = !op;
    return true;
  }
  mountPanePlugins() {
    if (!this.head) return;
    this._mountedChips ||= new Map();
    this._mountedActions ||= new Map();
    const chipAnchor = this._chipAnchor?.parentNode === this.head ? this._chipAnchor : (this.cacheEl?.parentNode === this.head ? this.cacheEl : null);
    for (let i = 0; i < paneChips.length; i++) {
      const fn = paneChips[i];
      if (this._mountedChips.has(fn)) continue;
      const node = fn(this);
      if (!node) continue;
      let before = chipAnchor;
      for (let j = i + 1; j < paneChips.length; j++) {
        const next = this._mountedChips.get(paneChips[j]);
        if (next?.parentNode === this.head) { before = next; break; }
      }
      this.head.insertBefore(node, before);
      this._mountedChips.set(fn, node);
    }
    if (this._actsEl) {
      for (let i = 0; i < paneActions.length; i++) {
        const fn = paneActions[i];
        if (this._mountedActions.has(fn)) continue;
        const node = fn(this);
        if (!node) continue;
        let before = null;
        for (let j = i + 1; j < paneActions.length; j++) {
          const next = this._mountedActions.get(paneActions[j]);
          if (next?.parentNode === this._actsEl) { before = next; break; }
        }
        this._actsEl.insertBefore(node, before);
        this._mountedActions.set(fn, node);
      }
    }
  }
  onAgentAttached(m) {
    if (!m?.agent || typeof m.agent !== 'object') return;
    this.releasedRun = null;
    this.wsTitle = null;
    this.refreshing?.abort();
    this.refreshing = null;
    this.info.agent = m.run && !m.agent.run ? { ...m.agent, run: m.run } : m.agent;
    const attachedRun = this.info.agent?.run || '';
    if (attachedRun) this.releasedRuns?.delete(attachedRun);
    this.agentEventAt = Date.now();
    this.wsAgent = { run: attachedRun, at: this.agentEventAt, socket: this.sock, generation: this.sock?.generation };
    this.info.unmanaged = undefined;
    this.info.awaitingViewer = false;
    if (typeof m.pinned === 'boolean') this.info.pinned = m.pinned;
    if (typeof m.title === 'string') this.info.title = m.title;
    this.mountPanePlugins?.();
    this.syncRail?.();
    const current = hostFocused(this.hostID) && app.wsId === this.info.ws && panes.get(this.key) === this;
    if (current) app.terms.set(this.id, this.info);
    this.update();
    this.chat?.onLifecycleChange?.();
    if (isFloating(this)) floating.paint();
    if (!current) return;
    renderTabs();
    const tab = tabOf(this.ctx, this.key);
    applyBroadcast(tab);
    reconcileBroadcast(tab);
    bus.emit('terminals-changed');
  }
  onAgentReleased(m) {
    const releasedId = (typeof m?.run === 'string' && m.run) || this.info.agent?.run || '';
    this.releasedRun = releasedId || true;
    if (releasedId) {
      const released = (this.releasedRuns ||= new Set());
      released.delete(releasedId);
      released.add(releasedId);
      while (released.size > 32) released.delete(released.values().next().value);
    }
    this.wsAgent = null;
    this.agentEventAt = Date.now();
    this.wsTitle = null;
    this.refreshing?.abort();
    this.refreshing = null;
    const hadAgent = !!this.info.agent;
    this.info.agent = undefined;
    this.info.awaitingViewer = false;
    this.info.pinned = m?.pinned === true;
    if (typeof m?.title === 'string') this.info.title = m.title;
    if (Array.isArray(m?.command) && m.command.length) this.info.command = m.command;
    this.inputHold.drop();
    this.syncRail?.();
    const current = hostFocused(this.hostID) && app.wsId === this.info.ws && panes.get(this.key) === this;
    if (current) app.terms.set(this.id, this.info);
    if (this.info.alive !== false && typeof AgentChat === 'function') AgentChat.clearStoredPreference?.(this);
    this.update();
    if (hadAgent) this.chat?.onLifecycleChange?.();
    if (isFloating(this)) floating.paint();
    if (!current) return;
    renderTabs();
    const tab = tabOf(this.ctx, this.key);
    applyBroadcast(tab);
    reconcileBroadcast(tab);
    bus.emit('terminals-changed');
  }
  onHeadUpdate(fn) {
    if (typeof fn === 'function') (this._headUpdaters ||= []).push(fn);
  }
  // Pane-head usage and explicit session entries (T10). The usage entry
  // appears only after the first report; a manually started CLI also needs a
  // native session that proves its accounting.
  updateMembersEntry(card = this.card()) {
    const hidden = !this.agent || !(card?.members?.length || hasRunTasks(this.hostID, this.ws, this.agent.run));
    if (this.membersBtn.hidden !== hidden) this.membersBtn.hidden = hidden;
  }
  updateAgentInfo() {
    const a = this.card();
    const on = !!this.agent;
    const run = on ? (this.agent.run || '__agent__') : '';
    if (on) this.mountPanePlugins?.();
    const headChanged = this._headAgentRun === undefined
      ? (this._headHadAgent !== undefined && on !== this._headHadAgent)
      : run !== this._headAgentRun;
    this._headAgentRun = run;
    this._headHadAgent = on;
    if (headChanged) {
      for (const fn of this._headUpdaters || []) fn(this);
    }
    // FT4-04: 「需确认」/「只读」 for a launch without full permission.
    const perm = on ? permissionMark(a) : null;
    const permHidden = !perm;
    if (this.permEl.hidden !== permHidden) this.permEl.hidden = permHidden;
    setText(this.permEl, perm?.text || '');
    const permTitle = perm?.title || '';
    if (this.permEl.title !== permTitle) this.permEl.title = permTitle;
    const permLevel = perm?.level || '';
    if (this.permEl.dataset.level !== permLevel) this.permEl.dataset.level = permLevel;
    const usage = this.usageOf();
    // Before the first usage report the header showed 「上下文 — · 压缩 —」,
    // which reads like a read failure. Show the entry only once there is data;
    // fields that are still unknown are omitted, not dashed (OR-020).
    const head = usageHead(usage);
    const showUsage = !!usage && head.known;
    const metrics = usageMetrics(usage);
    const model = metrics.model;
    const modelHidden = !model;
    if (this.modelEl.hidden !== modelHidden) this.modelEl.hidden = modelHidden;
    setText(this.modelEl, model || '');
    const modelTitle = model ? `模型：${model}（原生会话当前模型）` : '';
    if (this.modelEl.title !== modelTitle) this.modelEl.title = modelTitle;
    const usageHidden = !showUsage;
    if (this.usageEl.hidden !== usageHidden) this.usageEl.hidden = usageHidden;
    const chip = showUsage && on ? cacheChip(a) : null;
    const cacheHidden = !chip;
    if (this.cacheEl.hidden !== cacheHidden) this.cacheEl.hidden = cacheHidden;
    if (chip) {
      setText(this.cacheEl, chip.text);
      if (this.cacheEl.title !== chip.title) this.cacheEl.title = chip.title;
      this.cacheEl.classList.toggle('warn', chip.warn);
      this.cacheEl.classList.toggle('cold', chip.cold);
    }
    const changeHidden = !on && !this.info.unmanaged?.engine;
    if (this.changeBtn.hidden !== changeHidden) this.changeBtn.hidden = changeHidden;
    this.renderCheck(on ? a?.lastCheck : null);
    const moreHidden = !on && !(this.info.alive && this.info.unmanaged?.engine);
    if (this.moreBtn.hidden !== moreHidden) this.moreBtn.hidden = moreHidden;
    this.updateMembersEntry(a);
    interruptChip(this.stopChip, this.agent?.run, this.hostID);
    if (!showUsage) {
      if (usagePop && usagePane === this) closeUsagePopover();
      return;
    }
    setText(this.usageFull, head.text);
    const capacity = metrics.window ? '/' + formatCompactTokens(usage.window) : '';
    setText(this.usageContext, metrics.context ? `${head.percent === null ? '' : '· '}${formatCompactTokens(usage.context)}${capacity}` : '');
    setText(this.usageMini, head.percent === null ? '用量' : `${head.percent}%`);
    paintCtxMeter(this.usageMeter, head.percent, head.level);
    const detail = usageTooltip(usage);
    if (this.usageEl.title !== detail) this.usageEl.title = detail;
    const usageAria = '用量详情：' + (chip ? chip.text + '；' : '') + detail.replace(/\n/g, '；');
    if (this.usageEl.getAttribute?.('aria-label') !== usageAria) this.usageEl.setAttribute('aria-label', usageAria);
    this.usageEl.classList.toggle('warn', head.warn);
    if (usagePop && usagePane === this) fillUsagePopover(this);
  }
  renderCheck(last, now = Date.now()) {
    const chip = checkChip(last, now);
    this.checkLast = chip ? last : null;
    const checkHidden = !chip;
    if (this.checkEl.hidden !== checkHidden) this.checkEl.hidden = checkHidden;
    if (chip) checkPanes.add(this); else checkPanes.delete(this);
    if (!chip) return;
    if (this.checkEl.textContent !== chip.text) this.checkEl.textContent = chip.text;
    if (this.checkEl.title !== chip.title) this.checkEl.title = chip.title;
    const checkAria = chip.title.replace(/\n/g, '；');
    if (this.checkEl.getAttribute?.('aria-label') !== checkAria) this.checkEl.setAttribute('aria-label', checkAria);
    if (this.checkEl.dataset.tone !== chip.tone) this.checkEl.dataset.tone = chip.tone;
    tickCheckChips();
  }
  // Scroll to the command's own line (Claude `● Bash(…)`, Codex `• Ran …`)
  // in the normal buffer, never a guessed row.
  jumpToCheck() {
    const last = this.checkLast;
    const buf = this.term?.buffer?.active;
    if (!last || !buf) return;
    if (buf.type !== 'normal') { toast('终端当前是全屏界面，无法定位这条命令', 'warn'); return; }
    const row = locateCommandRow(logicalLines(buf), last.command);
    if (row === null || !this.rail?.jumpTo(row)) toast('这条命令已不在终端的回滚记录中', 'warn');
  }
  // Released panes still receive CLI state through the sidebar's shared read.
  cancelCwdObservation() {
    this.refreshing?.abort();
    this.refreshing = null; // release/dispose invalidates the in-flight owner
    this.cwdSoon?.cancel();
    for (const timer of this.probes || []) clearTimeout(timer);
    this.probes = [];
  }
  // A submitted command can spend seconds in a wrapper before exec'ing the
  // real CLI (the old 600 ms check missed it). Observe this terminal a bounded
  // number of times after Enter; idle shells are never scanned on a timer.
  observeStartup() {
    if (this.released || this.agent) return; // managed Agent state is pushed by loomd
    for (const timer of this.probes) clearTimeout(timer);
    this.probes = [];
    for (const ms of [600, 1600, 4000, 8000]) {
      this.probes.push(setTimeout(() => {
        if (isFloating(this) || panes.get(this.key) === this) this.refreshCwd();
      }, ms));
    }
  }
  async refreshCwd() {
    if (this.released || this.refreshing) return;
    // A slow response may arrive after a workspace switch or after the pane was
    // closed. Capture the scope before awaiting and never let that stale result
    // touch the new workspace's terminal map or emit a current-scope event.
    const ws = this.info.ws;
    const key = this.key;
    const hostID = this.hostID;
    if (!isFloating(this) && (!hostFocused(hostID) || app.wsId !== ws || panes.get(key) !== this)) return;
    const owner = this.refreshing = new AbortController();
    try {
      const t = await apiFor(hostID).terminal(this.id, { signal: owner.signal });
      if (this.refreshing !== owner || this.released || (!isFloating(this) && (!hostFocused(hostID) || app.wsId !== ws || panes.get(key) !== this)) || t.ws !== ws) return;
      this.observeTerminal(t);
    } catch { /* gone */ }
    finally { if (this.refreshing === owner) this.refreshing = null; }
  }
  // The sidebar's all-workspace read also observes CLIs started by an
  // external writer or a wrapper that outlasted the startup probes. Reuse
  // that read for panes and delivery targets rather than keeping two views.
  observeTerminal(t, after = null) {
    if (this.gone) return;
    const current = hostFocused(this.hostID) && app.wsId === this.info.ws && panes.get(this.key) === this;
    if ((!current && !isFloating(this)) || t.ws !== this.info.ws || t.id !== this.id) return;
    const batch = after && !Array.isArray(after) ? after : null;
    const incomingRun = t.agent?.run || '';
    const currentRun = this.info.agent?.run || '';
    const releasedHit = !!(t.agent && (
      this.releasedRun === true
      || (this.releasedRun && incomingRun === this.releasedRun)
      || (incomingRun && this.releasedRuns?.has(incomingRun))
    ));
    const staleAgentTransition = Number.isFinite(batch?.startedAt)
      && Number.isFinite(this.agentEventAt)
      && batch.startedAt <= this.agentEventAt
      && (!!t.agent !== !!this.info.agent || incomingRun !== currentRun);
    const liveWsStrip = !t.agent && !!this.wsAgent && !!this.info.agent
      && currentRun === this.wsAgent.run
      && !Number.isFinite(batch?.startedAt)
      && !!this.sock?.open
      && this.wsAgent.socket === this.sock
      && this.wsAgent.generation === this.sock.generation;
    if (releasedHit || staleAgentTransition || liveWsStrip) {
      if (current) app.terms.set(this.id, this.info);
      return;
    }
    if (this.releasedRun) this.releasedRun = null;
    if (this.wsAgent && (!t.agent || incomingRun !== this.wsAgent.run)) this.wsAgent = null;
    // A complete observation supersedes the pending single-terminal read.
    // Keep its owner check effective even if the transport finishes after abort.
    this.refreshing?.abort();
    this.refreshing = null;
    const infoSnap = (info) => JSON.stringify([
      info.alive, info.exitCode ?? null, !!info.awaitingViewer,
      info.cwd || '', info.cwdNow || '', info.title || '', !!info.pinned,
      info.command || null, info.agent || null, info.unmanaged || null,
      info.unmanagedExited || null, info.remote || null, info.remoteEnded || null,
      info.setup || null, info.scheduled || null, info.creator || null,
    ]);
    const beforeInfo = infoSnap(this.info);
    const before = unmanagedSignature(this.info.unmanaged);
    const beforeState = this.info.unmanaged?.state || '';
    const wasAlive = this.info.alive;
    const wasAwaitingViewer = !!this.info.awaitingViewer;
    const wasAgent = !!this.info.agent;
    const prevRun = this.info.agent?.run || '';
    const wasPinned = this.info.pinned === true;
    const keptExitCode = this.info.exitCode;
    const keptUnmanagedExited = this.info.unmanagedExited;
    const beforeLabel = wasAgent ? null : this.label();
    const beforeRemote = remoteSignature(this.info.remote);
    const creatorSignature = (c) => JSON.stringify(c ? [c.execution, c.name, c.state, c.outcome, c.error] : null);
    const beforeCreator = creatorSignature(this.info.creator);
    Object.assign(this.info, t);

    // Ordinary terminal snapshots omit a false pin after clearing a manual
    // name. Replace that fact together with the current CLI observation.
    if (!t.agent) this.info.pinned = t.pinned === true;
    this.info.agent = t.agent;
    this.info.awaitingViewer = this.info.alive === false ? false : !!t.awaitingViewer;
    this.info.unmanaged = t.unmanaged;
    this.info.remote = t.remote;
    this.info.remoteEnded = t.remoteEnded;
    this.info.setup = t.setup;
    this.info.scheduled = t.scheduled;
    // Monotonic WS exit guard: an older in-flight HTTP snapshot must never
    // flip alive back to true, clear exitCode, or resurrect a dead unmanaged CLI.
    if (this.exited) {
      this.info.alive = false;
      this.info.awaitingViewer = false;
      if ((this.info.exitCode === undefined || this.info.exitCode === null) && keptExitCode !== undefined && keptExitCode !== null) {
        this.info.exitCode = keptExitCode;
      }
      this.info.unmanagedExited = keptUnmanagedExited || this.info.unmanagedExited || this.info.unmanaged;
      this.info.unmanaged = undefined;
    }
    // Preserve newer live WS OSC titles over out-of-order unpinned HTTP snapshots.
    const keepWsTitle = !t.agent && !this.info.pinned && !wasPinned && this.wsTitle && (
      (this.sock?.open && this.wsTitle.socket === this.sock && this.wsTitle.generation === this.sock.generation)
      || (Number.isFinite(batch?.startedAt) && batch.startedAt <= this.wsTitle.at)
    );
    if (keepWsTitle) this.info.title = this.wsTitle.title;
    else if (t.agent || this.info.pinned || wasPinned) this.wsTitle = null;
    const infoChanged = infoSnap(this.info) !== beforeInfo;
    if (current) app.terms.set(this.id, this.info);
    // A complete list installs every pane's identity before any observation
    // renders or reconciles the group. Single-terminal observations run now.
    const chatEngine = this.info.agent?.engine || this.info.unmanaged?.engine;
    if (batch?.save !== false && this.info.alive !== false && chatEngine !== 'claude' && chatEngine !== 'codex' && typeof AgentChat === 'function') {
      AgentChat.clearStoredPreference?.(this);
    }
    const observed = () => {
      if (wasAgent && !this.info.agent) {
        this.inputHold.drop();
      }
      if (this.info.agent) this.mountPanePlugins?.();
      const wasObserved = !!this._observedOnce;
      if (infoChanged || !wasObserved) {
        this.syncRail?.();
        this.applySetupSummary({ update: false });
        this._observedOnce = true;
      }
      if (infoChanged || this._updateDirty || !wasObserved) {
        const isVisible = typeof visiblePane !== 'function'
          || (isFloating(this) ? (typeof floating !== 'undefined' && !!floating?.visible?.(this)) : visiblePane(this.key));
        if (isVisible) {
          this._updateDirty = false;
          this.update(batch ? { dedupe: false } : undefined);
          if (batch) {
            const view = this.el?.closest?.('.term-tabview');
            if (view?._tab) (batch.dirtyDedupeTabs ||= new Set()).add(view._tab);
          }
        } else {
          this._updateDirty = true;
          if (infoChanged || !wasObserved) this.updateSshDrop?.();
        }
      }
      const nextRun = this.info.agent?.run || '';
      if (this.chat?.active && (wasAlive !== this.info.alive || wasAwaitingViewer !== !!this.info.awaitingViewer || (keptExitCode ?? null) !== (this.info.exitCode ?? null) || wasAgent !== !!this.info.agent || prevRun !== nextRun)) {
        this.chat.onLifecycleChange?.();
      }
      if (typeof syncRemotePoller === 'function') syncRemotePoller();
      if (infoChanged && isFloating(this)) floating.paint();
      const nextState = this.info.unmanaged?.state || '';
      if (nextState && nextState !== beforeState) this.notifyGenericState(this.info.unmanaged);
      if (!current) return;
      const manualLabelChanged = !this.info.agent && this.label() !== beforeLabel;
      // Counts and the sidebar only need identity/liveness changes; usage grows
      // without moving any Agent count. The tab label follows the native title
      // (or the pinned user title), so it is re-rendered here too.
      if (unmanagedSignature(this.info.unmanaged) === before && this.info.alive === wasAlive && wasAgent === !!this.info.agent && prevRun === nextRun && !manualLabelChanged) {
        if (remoteSignature(this.info.remote) !== beforeRemote || creatorSignature(this.info.creator) !== beforeCreator) {
          if (batch) batch.dirtyTabs = true;
          else renderTabs(); // the tab's 「→ host」 and creator tooltip
        }
      } else if (batch) {
        batch.dirtyTabs = true;
        batch.changed = true;
        if (batch.dirtyBroadcastTabs !== null) {
          const tab = tabOf(this.ctx, this.key);
          if (tab) (batch.dirtyBroadcastTabs ||= new Set()).add(tab);
        }
      } else {
        renderTabs();
        const tab = tabOf(this.ctx, this.key);
        applyBroadcast(tab);
        reconcileBroadcast(tab);
        bus.emit('terminals-changed');
      }
    };
    if (batch) batch.runs.push(observed);
    else if (after) after.push(observed);
    else observed();
  }
  // FT66-02: offer 「重新连接」 for a dropped ssh session. Re-rendered only
  // when the offer changes, so block and refresh traffic never flickers it.
  blockList() { return [...this.blocks.recs.values()].map((r) => r.b); }
  sshOpts() { return { retriedAfter: this.sshRetriedAfter, dismissed: this.sshDismissed }; }
  updateSshDrop() {
    if (this.agent || !this.info?.alive || this.info.remote || this.info.remoteEnded?.via !== 'ssh' || !this.info.remoteEnded?.line) {
      if (!this.sshShown) return;
      this.sshShown = null;
      this.sshEl.hidden = true;
      this.sshEl.replaceChildren();
      bus.emit('ssh-drops');
      return;
    }
    const d = sshDrop(this.info, this.blockList(), this.sshOpts());
    if ((d?.key || '') === (this.sshShown?.key || '')) return;
    this.sshShown = d;
    this.sshEl.hidden = !d;
    if (!d) this.sshEl.replaceChildren();
    else {
      const t = dropText(d);
      this.sshEl.title = t.title;
      this.sshEl.setAttribute('aria-label', t.text);
      this.sshEl.replaceChildren(icon('warn'), h('span.ssh-drop-text', t.text),
        h('button.btn.sm', { type: 'button', onclick: () => this.reconnectSsh() }, '重新连接'),
        h('button.icon-btn', { type: 'button', title: '不再提示', 'aria-label': '关闭 ssh 断开提示', onclick: () => { this.sshDismissed = d.key; this.updateSshDrop(); } }, icon('x')));
    }
    bus.emit('ssh-drops');
  }
  // Re-read the terminal, type the line only if the drop shown is still the
  // state (stillDropped), and keep the offer when the write failed.
  // expect: the offer the user confirmed (全部重连 lists them first); a
  // different one since then is not typed.
  async reconnectSsh(expect = null) {
    const shown = this.sshShown;
    if (!shown || this.sshBusy || (expect && shown.key !== expect)) return false;
    this.sshBusy = true;
    const key = this.key;
    try {
      let t;
      try { t = await apiFor(this.hostID).terminal(this.id); } catch (e) { toastError('重新连接失败：', e, { context: failureContext({ hostID: this.hostID, workspace: this.info.ws, terminal: this.info.id }) }); return false; }
      if (paneOf(this.id, this.hostID) !== this) return false;
      Object.assign(this.info, t);
      this.info.remote = t.remote; this.info.remoteEnded = t.remoteEnded;
      const blocks = this.blockList();
      if (!stillDropped(shown.key, this.info, blocks, this.sshOpts())) {
        toast('终端状态已变化，没有重新连接', 'warn');
        this.update();
        return false;
      }
      if (!(await writeTo(this.id, reconnectInput(shown.line), this.hostID))) return false; // writeTo said why; the offer stays
      this.sshDismissed = shown.key;
      this.sshRetriedAfter = latestCommand(blocks)?.seq || 0;
      this.updateSshDrop();
      this.cwdSoon(); this.observeStartup(); // what an Enter typed here would do
      return true;
    } finally { this.sshBusy = false; }
  }
  // A manual CLI transition asks the shell for a fresh host snapshot. That
  // snapshot owns its notification, including when no page is open.
  notifyGenericState(u) {
    const message = terminalSignalMessage(this.id, u, this.info.cwdNow || this.info.cwd || '', workspaceLevel(this.ws));
    if (message) terminalSignal({ ...message, hostID: this.hostID });
  }
  // EX1-06: a plain shell's long command ended out of sight: the tab gets an
  // unread mark in the result's color until the pane is focused, and the
  // shell gets the D58 done signal.
  commandDone(b) {
    if (this.isAgentPane || (isFloating(this) ? floating.visible(this) : visiblePane(this.key))) return;
    this.cmdNews = isFailed(b) ? 'fail' : 'ok';
    renderTabs();
    terminalSignal({ ...commandDoneMessage(this.id, b, this.info.cwdNow || this.info.cwd || ''), hostID: this.hostID });
  }
  // called whenever the pane is shown: it becomes the most recently used xterm
  ensureOpen({ refit = true } = {}) {
    if (this.chat?.active) {
      if (!this.el?.isConnected || !this.el.offsetWidth) return;
      if (this.released) this.revive();
      else if (!this.term) this.makeTerm();
      if (!this.sock) this.connect();
      pool.touch(poolKey(this.id, this.hostID));
      if (this._updateDirty) { this._updateDirty = false; this.update(); }
      if (this.chat?.active) {
        const timing = switchTimings.pending(this);
        switchTimings.stop(timing, 'non-xterm-surface');
        this.sendViewerReady?.();
        return;
      }
    }
    if (!this.host.isConnected || !this.host.offsetWidth) return;
    if (this.released) this.revive();
    else if (!this.term) this.makeTerm();
    if (this._updateDirty) { this._updateDirty = false; this.update(); }
    if (this.chat?.active) {
      const timing = switchTimings.pending(this);
      switchTimings.stop(timing, 'non-xterm-surface');
      if (!this.sock) this.connect();
      pool.touch(poolKey(this.id, this.hostID));
      this.sendViewerReady?.();
      return;
    }
    if (!this.host.isConnected || !this.host.offsetWidth) return;
    this.syncFont({ refit });
    // A hidden pane's last frame of output may still be queued; it belongs on
    // screen before the reveal continues.
    this.flushOutbox();
    const timing = switchTimings.pending(this);
    switchTimings.mark(timing, 'outputFlushMs');
    // W1: a pane the background queue has not reached yet is connected now,
    // ahead of the queue, because the user is looking at it.
    if (!this.sock) this.connect();
    pool.touch(poolKey(this.id, this.hostID));
    if (this.opened) {
      this._gridCache = null;
      this.reattachWebgl();
      this.term?._core?._viewport?.queueSync?.();
      this.sendViewerReady?.();
      return;
    }
    this._gridCache = null;
    this.openTerm();
    this.opened = true;
    this.attachWebgl();
    this.term?._core?._viewport?.queueSync?.();
    if (refit) this.refit();
    this.sendViewerReady?.();
  }
  // Parked panes miss settings events. A hidden xterm also retains its last
  // valid DOM measurement when an option change measures zero. Refresh that
  // cache once on reveal, before WebGL can draw, without measuring warm repeats.
  syncFont({ refit = true } = {}) {
    const options = this.term.options, fontSize = termFontSize(), fontFamily = fontFamilyFor(app.settings.termFontFamily);
    const fontChanged = options.fontSize !== fontSize || options.fontFamily !== fontFamily;
    const remeasure = this.term.element && !fontChanged && this.fontMeasurementPending && this.host.offsetHeight;
    const lineChanged = options.lineHeight !== app.settings.termLineHeight;
    if (options.fontSize !== fontSize) options.fontSize = fontSize;
    if (options.fontFamily !== fontFamily) options.fontFamily = fontFamily;
    if (lineChanged) options.lineHeight = app.settings.termLineHeight;
    if (remeasure) {
      const char = this.term._core._charSizeService;
      char.measure();
      this.fontMeasurementPending = !char.hasValidSize;
    }
    if (fontChanged || lineChanged || remeasure) {
      this._gridCache = null;
      this.fit?.clearPaddingCache?.();
      if (refit) this.refit();
    }
  }
  // Renderer setup is shared by reveal and background color controls. Fitting
  // and WebGL still belong to the visible pane; opening never resets its TUI.
  syncEdits() {
    if (!this.edits && this.term?.element && this.isAgentPane) {
      this.edits = new TerminalEdits(this);
      this.term.loadAddon(this.edits);
    }
  }
  openTerm() {
    if (!this.term || this.term.element) return;
    this._gridCache = null;
    this._hostRect = null;
    this.fit?.setMeasuredRect?.(null);
    this.fit?.clearPaddingCache?.();
    this.term.open(this.host);
    this.syncEdits();
    // FT69-01: right after xterm's own double-click selection (now stopping
    // at Chinese punctuation; the same press, so nothing wider is drawn), a
    // Han cell narrows it to the word. Attach on term.element so forced
    // selection in mouse-reporting TUIs still reaches this handler.
    this.term.element?.addEventListener?.('mousedown', (e) => { if (e.detail === 2) this.selectCjkWord(e); });
    // DPR rounding can change cell height without resizing the CSS host.
    const core = this.term._core;
    core._register(core._coreBrowserService.onDprChange(() => { this._gridCache = null; this.fit?.clearPaddingCache?.(); this.refit(); }));
    this.fontMeasurementPending = !core._charSizeService.hasValidSize;
    // Registered after CharSizeService's listener: every font write has
    // already measured. Hidden measurements can retain an older valid size.
    core._register(core.optionsService.onMultipleOptionChange(['fontFamily', 'fontSize'], () => {
      this._gridCache = null;
      this.fit?.clearPaddingCache?.();
      this.fontMeasurementPending = !this.host.isConnected || !this.host.offsetWidth || !this.host.offsetHeight || !core._charSizeService.hasValidSize;
    }));
    core._register(core.optionsService.onMultipleOptionChange(['lineHeight', 'letterSpacing'], () => { this._gridCache = null; this.fit?.clearPaddingCache?.(); }));
    bindTerminalIme(this.term, () => agentNewline(this.agent, this.info?.unmanaged), (e) => this.onKey(e), () => agentCtrlEnter(this.agent, this.info?.unmanaged));
    this.term.textarea?.addEventListener('focus', () => onFocus(this.key));
    this.term.textarea?.setAttribute('aria-label', `终端：${this.label()}`);
    if (!this.ro) {
      this.ro = new ResizeObserver((entries) => {
        const entry = entries?.[entries.length - 1];
        const rect = entry?.contentRect;
        if (rect && rect.width > 0 && rect.height > 0) {
          if (this._hostRect && this._hostRect.width === rect.width && this._hostRect.height === rect.height) return;
          this._hostRect = { width: rect.width, height: rect.height };
          this.fit?.setMeasuredRect?.(this._hostRect);
        } else {
          if (!this._hostRect) return;
          this._hostRect = null;
          this.fit?.setMeasuredRect?.(null);
        }
        this._gridCache = null;
        this.refit();
        this.sendViewerReady?.();
      });
      this.ro.observe(this.host);
      // The callback shares openTerm's scope with the font listeners. Tie it
      // to this renderer so an evicted pane cannot retain its scrollback.
      core._register({ dispose: () => { this.ro.disconnect(); this.ro = null; } });
    }
    if (!this._viewerOpen) this.sendViewerReady?.();
  }
  scheduleWebglRetry() {
    const retries = this._webglRetries || 0;
    if (retries >= 2 || typeof setTimeout !== 'function') return;
    if ((typeof document !== 'undefined' && document.hidden) || !(this.host?.offsetWidth > 0)) return;
    if (this._webglRetryTimer && typeof clearTimeout === 'function') clearTimeout(this._webglRetryTimer);
    this._webglRetries = retries + 1;
    const delay = retries === 0 ? 600 : 2000;
    this._webglRetryTimer = setTimeout(() => {
      this._webglRetryTimer = 0;
      if (!this.opened || this.released || !this.term) return;
      if ((typeof document === 'undefined' || !document.hidden) && this.host?.offsetWidth > 0) {
        this.reattachWebgl({ resetRetries: false });
        if (this.gl) this.refit();
      }
    }, delay);
  }
  attachWebgl() {
    if (!WebglAddon || this.gl || !this.opened || this.released || !this.term) return;
    if (this._webglRetryTimer && typeof clearTimeout === 'function') {
      clearTimeout(this._webglRetryTimer);
      this._webglRetryTimer = 0;
    }
    if (this._webglStableTimer && typeof clearTimeout === 'function') {
      clearTimeout(this._webglStableTimer);
      this._webglStableTimer = 0;
    }
    let gl = null;
    try {
      // Preserve drawing buffer in the Mac native shell so WKWebView snapshots
      // and idle compositor readbacks never observe a cleared black WebGL canvas.
      gl = new WebglAddon(typeof inNativeShell === 'function' && inNativeShell());
      const handleLost = () => {
        if (this.gl !== gl) return;
        this._glLost = true;
        count('terminal.webglLost');
        this.dropWebgl();
        const render = this.term?._core?._renderService;
        if (this.term?.rows > 0 && typeof render?._renderRows === 'function') {
          try { render._renderRows(0, this.term.rows - 1); } catch {}
        }
        this.scheduleWebglRetry();
      };
      // The browser took the context: DOM renderer until the pane is shown again.
      gl.onContextLoss(handleLost);
      if (typeof webglPool !== 'undefined') webglPool.reserve?.(poolKey(this.key, this.hostID));
      this._gridCache = null;
      this.term.loadAddon(gl);
      const canvas = gl._renderer?._canvas;
      if (canvas && typeof canvas.addEventListener === 'function') {
        const onCanvasLost = () => handleLost();
        canvas.addEventListener('webglcontextlost', onCanvasLost);
        this._webglCleanup = () => {
          try { canvas.removeEventListener('webglcontextlost', onCanvasLost); } catch {}
        };
      }
      this.gl = gl;
      this._glLost = false;
      this.webgl = true;
      if (typeof webglPool !== 'undefined') webglPool.add(poolKey(this.key, this.hostID), this);
    } catch {
      this._webglCleanup?.();
      this._webglCleanup = null;
      this.gl = null;
      this.webgl = false;
      try { gl?.dispose?.(); } catch {}
    }
  }
  // Over the WebGL budget, or the context was lost: back to the DOM renderer.
  dropWebgl() {
    const gl = this.gl;
    this.gl = null; this.webgl = false;
    if (this._webglStableTimer && typeof clearTimeout === 'function') {
      clearTimeout(this._webglStableTimer);
      this._webglStableTimer = 0;
    }
    this._webglCleanup?.();
    this._webglCleanup = null;
    if (typeof webglPool !== 'undefined') webglPool.delete(poolKey(this.key, this.hostID));
    if (gl?._renderer?._contextRestorationTimeout && typeof clearTimeout === 'function') {
      clearTimeout(gl._renderer._contextRestorationTimeout);
      gl._renderer._contextRestorationTimeout = undefined;
    }
    const renderer = gl?._renderer;
    const glCtx = renderer?._gl;
    const glCanvas = renderer?._canvas;
    const layers = renderer?._renderLayers;
    try { gl?.dispose(); } catch { /* the terminal is being disposed */ }
    try { if (glCtx && !glCtx.isContextLost?.()) glCtx.getExtension?.('WEBGL_lose_context')?.loseContext?.(); } catch {}
    if (glCanvas) { glCanvas.width = 0; glCanvas.height = 0; }
    if (Array.isArray(layers)) {
      for (const layer of layers) if (layer?._canvas) { layer._canvas.width = 0; layer._canvas.height = 0; }
    }
    // DOM measures fractional glyph widths. WebGL rounds to device pixels.
    // Switching renderers doesn't fire ResizeObserver on a fixed-size host.
    if (gl) {
      this._gridCache = null;
      if (this.sock && !this.released) this.refit();
    }
  }
  // Shown again without a context: WebGL is attached right here, in the
  // reveal's frame, and draws the rows synchronously. Measured with a CDP
  // screencast (e2e-term-more): the DOM renderer that took over while the
  // pane was hidden paints an empty first frame when shown, and swapping
  // later (perf_w7w9: after one DOM frame, from a task) showed that empty
  // frame; xterm's own first WebGL draw waits for its next render frame, so
  // the draw is forced (RenderService _renderRows; pinned xterm 6, skipped if
  // absent).
  reattachWebgl({ resetRetries = true } = {}) {
    if (!this.opened || this.released || !this.term) return;
    if (this.gl) {
      const lost = this._glLost || Boolean(this.gl._renderer?._gl?.isContextLost?.());
      if (!lost) {
        if (typeof webglPool !== 'undefined') webglPool.touch(poolKey(this.key, this.hostID));
        return;
      }
      this.dropWebgl();
    }
    if (!WebglAddon || !this.host?.offsetWidth) return;
    count('terminal.webglAttached');
    this.attachWebgl();
    const attachedGl = this.gl;
    if (attachedGl && !attachedGl._renderer?._gl?.isContextLost?.()) {
      this._glLost = false;
      if (this._webglStableTimer && typeof clearTimeout === 'function') {
        clearTimeout(this._webglStableTimer);
        this._webglStableTimer = 0;
      }
      if (resetRetries) {
        this._webglRetries = 0;
      } else if (this._webglRetries > 0 && typeof setTimeout === 'function') {
        this._webglStableTimer = setTimeout(() => {
          this._webglStableTimer = 0;
          if (this.gl === attachedGl && !this._glLost && !attachedGl._renderer?._gl?.isContextLost?.()) {
            this._webglRetries = 0;
          }
        }, 5000);
      }
    } else {
      if (attachedGl) this.dropWebgl();
      if (!resetRetries) this.scheduleWebglRetry();
    }
    const render = this.term._core?._renderService;
    if (this.term.rows > 0 && typeof render?._renderRows === 'function') {
      try { render._renderRows(0, this.term.rows - 1); } catch {}
    }
  }
  // One PTY has one size for every view of the terminal (another browser
  // window, the Mac shell, a restored page). Only the view the user is
  // actually looking at and using owns that size: a background tab or an
  // unfocused window must not reflow the terminal away from the width the
  // focused view is reading. Those views keep the PTY's current grid instead
  // of fitting to their own host (Orca: isRendererPtyResizeAuthoritative /
  // shouldClaimRemoteDesktopViewport require visible + focused).
  //
  // In the Mac shell a native browser pane is a sibling view of the page, not
  // another client: while it holds the first responder the page's
  // document.hasFocus() is false but this window is still the active one. The
  // shell pushes its key state over the native bridge; trusting it keeps the
  // geometry with this client instead of dropping every refit until the page
  // happens to be focused again (U146: a refit after the browser pane closed
  // was dropped and the PTY kept the old split width).
  canClaimGeometry() {
    return document.visibilityState === 'visible' && (document.hasFocus() || nativeWindowKey === true);
  }
  // Returning to a pane hidden during a focus change needs a new number too.
  sendView(frame) {
    const focus = this.viewFocus;
    if (!focus) return this.sock.sendJSON(frame);
    if (!this.canClaimGeometry()) return false;
    if (this.viewClaim?.focus === windowFocus) {
      if (!this.viewClaim.seq) return false;
      frame.focusSeq = this.viewClaim.seq;
      return this.sock.sendJSON(frame);
    }
    const claim = this.viewClaim = { focus: windowFocus };
    const current = () => this.viewClaim === claim && this.sock?.open
      && windowFocus === claim.focus && !this.released && this.canClaimGeometry();
    focus.next(current).then(seq => {
      if (!seq || !current()) {
        if (this.viewClaim === claim) this.viewClaim = null;
        return;
      }
      claim.seq = seq;
      this.sendDisplay(true, Boolean(this.viewerLaunch && !this.viewerLaunch.sent));
      this.sendViewerReady();
      this.refit(true);
    }, () => {
      if (current()) this.showBanner('无法同步多个窗口的终端尺寸，请重新载入窗口。');
      if (this.viewClaim === claim) this.viewClaim = null;
    });
    return false;
  }
  sendDisplay(reclaim = false, allowUnopened = false) {
    if (!this.displaySupported || !this.sock?.open || this.syncing || this.released || (!this.opened && !allowUnopened) || this.info.alive === false
      || this.chat?.active || !this.canClaimGeometry() || !this.host.offsetWidth || !this.host.offsetHeight) return;
    const display = terminalDisplay(this.term), prev = this.sentDisplay;
    if (!reclaim && prev && display.fg === prev.fg && display.bg === prev.bg && display.cursor === prev.cursor
      && display.cell?.[0] === prev.cell?.[0] && display.cell?.[1] === prev.cell?.[1]) return;
    if (this.sendView({ type: 'display', display })) this.sentDisplay = display;
  }
  measuredGrid() {
    if (!this.term) return null;
    // When ResizeObserver is active and no resize/font/DPR change occurred,
    // reuse the cached proposed grid so keystrokes and mouse reports do not
    // force getComputedStyle + layout reflows on every event.
    if (this.ro && this._gridCache) return this._gridCache;
    if (!this.host.offsetWidth || !this.host.offsetHeight) {
      this._hostRect = null;
      this.fit?.setMeasuredRect?.(null);
      return null;
    }
    let proposed;
    try { proposed = this.fit.proposeDimensions(); } catch { return null; }
    const ok = proposed && [proposed.cols, proposed.rows].every((n) => Number.isSafeInteger(n) && n > 0) ? proposed : null;
    if (this.ro && ok) this._gridCache = ok;
    return ok;
  }
  // Request the measured grid after already received output. The parser grid
  // follows server boundaries only when that peer advertises output-end.
  // Once its final marker is parsed, history may reflow locally. Older peers
  // retain the published local-fit behavior, including ended-history fitting.
  // `now` bypasses the drag gate, never the parser fence.
  applyMeasuredGrid(now = false) {
    const proposed = this.measuredGrid();
    if (!proposed || this.released) return false;
    const g = this.inputGeometry(), flow = this.flow, epoch = flow?.epoch, term = this.term;
    g.wanted = proposed;
    if (this.syncing) return false; // retain the new measurement without disturbing replay
    this.sendDisplay();
    // Revealing a retained pane commonly measures the already-settled grid.
    // No buffer geometry changes here: an empty parser fence would only hold
    // subsequent input behind its background output. Still claim the PTY size
    // on reveal and align a composer's sub-cell remainder after a layout change.
    if (term.cols === proposed.cols && term.rows === proposed.rows && this.geometryInputReady()) {
      this.alignComposerToGrid(proposed.cols);
      if (this.canClaimGeometry() && (now ? (resizeGate.take(this), true) : resizeGate.allow(this))) this.sendResize();
      // No parser boundary is observed on this fast path. Finish the partial
      // diagnostic instead of leaving it pending or adding a fence for timing.
      // A changed-grid observation already waiting for its frame stays intact.
      const timing = switchTimings.pending(this);
      if (timing?.outputParsedMs === null) switchTimings.stop(timing, 'same-grid-no-fence');
      return true;
    }
    // Reuse a fence only while nothing has been written after it. Otherwise
    // the latest refit belongs after those bytes and invalidates the old one.
    if (g.fit && g.fit.version === this.writeVersion && g.fit.epoch === epoch) {
      g.fit.now ||= now;
      g.fit.switchSequence = switchTimings.pending(this)?.sequence;
      return true;
    }
    const fit = g.fit = { version: this.writeVersion, epoch, now: now || !!g.fit?.now,
      switchSequence: switchTimings.pending(this)?.sequence };
    this.flushOutbox();
    switchTimings.mark(switchTimings.pending(this), 'outputFlushMs');
    this.writeOp(() => {
      if (this.geometry !== g || g.fit !== fit) return;
      g.fit = null;
      if (this.released || this.term !== term || this.flow !== flow || flow?.epoch !== epoch || this.syncing || !this.canClaimGeometry()) return;
      const current = this.measuredGrid();
      if (!current) {
        if (g.waiter) this.claimOnActivity();
        return;
      }
      // This existing parser fence follows the reveal's queued output. Observe
      // it without adding a write, parser fence, resize or rendering request.
      // Queued fences retain a primitive token, not an evicted timing record.
      const pending = switchTimings.pending(this);
      const timing = pending?.sequence === fit.switchSequence ? pending : null;
      switchTimings.mark(timing, 'outputParsedMs');
      g.wanted = current;
      if (!flow?.outputFailure && (!flow?.outputEndSupported || flow.ended)) {
        this.remoteResize = true;
        try {
          if (flow?.outputEndSupported) term.resize(current.cols, current.rows);
          else this.fit.fit();
        } finally { this.remoteResize = false; }
        if (term.cols !== current.cols || term.rows !== current.rows) return;
      }
      this.alignComposerToGrid(current.cols);
      if (fit.now ? (resizeGate.take(this), true) : resizeGate.allow(this)) this.sendResize(current);
      // Sending a resize is not an observed inbound parser boundary. Keep
      // unknown grid/frame phases partial; diagnostics must add no fence.
      if (flow?.outputFailure) switchTimings.stop(timing, 'output-failed');
      else if (term.cols !== current.cols || term.rows !== current.rows) switchTimings.stop(timing, 'server-grid-pending');
      else switchTimings.afterGrid(timing, () => this.term === term && !this.released
        && this.hostID === activeHostID() && this.ws === app.wsId
        && !!this.el.offsetParent && document.visibilityState === 'visible');
    });
    return true;
  }
  inputGeometry() {
    return this.geometry ||= { term: this.term, hostID: this.hostID, id: this.id, wanted: null, known: null, sent: null, waiter: null };
  }
  geometryInputReady() {
    const g = this.geometry, wanted = g?.wanted;
    if (!wanted) return true;
    if (g.cancelled || g.fit || g.remote) return false;
    const same = size => size?.cols === wanted.cols && size?.rows === wanted.rows;
    // The HTTP fallback is still valid when the daemon's last reported size
    // matches this view. A changed size needs a ready WS, resize then input.
    if (!this.sock?.open) return same(g.known) && (!g.sent || same(g.sent));
    if (this.released || g.term !== this.term || g.hostID !== this.hostID || g.id !== this.id) return false;
    // Resize requests and user input share one ordered outbound stream. ptyd
    // applies the request before accepting the next input frame. Its inbound
    // resize event is an output boundary, not a request ack (same-size requests
    // emit none, and consecutive requests may share one boundary).
    // A later different server grid makes the next activity claim ours again.
    const sized = this.flow?.outputEndSupported ? (!g.known || same(g.known)) : same(this.term);
    if (this.viewFocus && this.canClaimGeometry() && (this.viewClaim?.focus !== windowFocus || !this.viewClaim.seq)) return false;
    return !this.syncing && sized && g.sent?.socket === this.sock && g.sent.generation === this.sock.generation && same(g.sent);
  }
  sendResize(grid = this.flow?.outputEndSupported ? this.measuredGrid() : this.term) {
    if (!grid) return false;
    const g = this.inputGeometry(), { cols, rows } = grid;
    if (g.fit) return false; // never publish the old grid while its fit is queued
    g.wanted = { cols, rows };
    const socket = this.sock;
    if (this.released || this.syncing || !socket?.open) return false;
    if (!this.sendView({ type: 'resize', cols, rows })) return false;
    // An older daemon report cannot confirm a size changed by this send.
    if (g.known?.cols !== cols || g.known?.rows !== rows) g.known = null;
    g.sent = { socket, generation: socket.generation, cols, rows };
    g.waiter?.check();
    return true;
  }
  waitForGeometry(g, signal) {
    // orderedInput serialises human input and owns this wait's timeout. Only
    // one callback is retained here; no second queue of user bytes is kept.
    return new Promise(resolve => {
      const finish = ok => {
        if (g.waiter !== waiter) return;
        g.waiter = null;
        signal.removeEventListener('abort', abort);
        resolve(ok);
      };
      const abort = () => finish(false);
      const waiter = { cancel: abort, check: () => {
        if (signal.aborted || this.geometry !== g || g.cancelled || this.released || g.term !== this.term || g.hostID !== this.hostID || g.id !== this.id) { finish(false); return; }
        if (this.sock?.open && this.geometryInputReady()) finish(true);
      } };
      g.waiter = waiter;
      signal.addEventListener('abort', abort, { once: true });
      waiter.check();
    });
  }
  cancelGeometryInput() {
    resizeGate.take(this);
    const g = this.geometry;
    if (!g) return;
    g.cancelled = !!g.waiter || !this.geometryInputReady();
    g.waiter?.cancel();
    // Keep the cancelled/grid state for queued input, without retaining xterm's scrollback.
    g.term = null; g.fit = null; g.remote = null;
  }
  // The grid stays left-aligned like Orca: a sub-cell remainder belongs wholly
  // on the right. Only the external composer needs that remainder so its box
  // ends on the same column as the terminal grid; xterm itself never shifts.
  alignComposerToGrid(cols) {
    const el = this.term?.element;
    const composer = this.el?.querySelector(':scope > .dq-composer');
    if (!el || !composer) return;
    try {
      const pad = this.fit?.padding?.();
      const padX = pad ? pad.horizontal : (() => { const cs = getComputedStyle(el); return parseFloat(cs.paddingLeft) + parseFloat(cs.paddingRight); })();
      const width = this._hostRect ? this._hostRect.width : el.getBoundingClientRect().width;
      const content = width - padX;
      const cell = this.term._core?._renderService?.dimensions?.css?.cell?.width || 0;
      if (!(cell > 0)) return;
      const remainder = Math.max(0, content - cols * cell);
      const value = remainder.toFixed(2) + 'px';
      if (composer._termRightRemainder !== value) {
        composer._termRightRemainder = value;
        composer.style.setProperty('--term-right-remainder', value);
      }
    } catch { /* an unmeasurable pane keeps its last composer alignment */ }
  }
  // A view that is not visible/focused keeps the PTY's current grid, so it
  // does not fight over the shared size. On real activity (key, paste, click,
  // focus, reveal) it re-fits to its own host and claims that size. Input
  // activity records the wanted grid immediately; its resize must precede
  // the key bytes on the wire, after already received output has been parsed.
  isActiveBroadcastTarget() {
    if (this.released || this.chat?.active || (typeof isFloating === 'function' && isFloating(this)) || document.hidden
      || (typeof activeHostID === 'function' && this.hostID !== activeHostID())
      || (typeof app !== 'undefined' && this.ws !== app.wsId)
      || typeof activeTab !== 'function' || typeof broadcastMember !== 'function') return false;
    if (typeof pendingNewTab !== 'undefined' && pendingNewTab?.selected && pendingNewTab.ctx === this.ctx) return false;
    const tab = activeTab();
    return !!tab && tabOf(this.ctx, this.key) === tab && broadcastMember(this) === true;
  }
  claimOnActivity() {
    if (this.released || !this.term || !this.canClaimGeometry() || !this.opened) return;
    const proposed = this.measuredGrid();
    const g = this.inputGeometry();
    if (!proposed) {
      // A visible split can shrink to just its header while a fit is
      // queued, and a zoomed-out active broadcast target cannot measure its
      // own box either. Keep the confirmed PTY size instead of blocking
      // broadcast on an obsolete measurement.
      if (g.wanted && g.known && !g.fit && !g.remote && !this.syncing && this.sock?.open && (this.isOnScreen() || this.isActiveBroadcastTarget?.())) {
        g.wanted = null;
        g.waiter?.check();
      }
      return;
    }
    g.wanted = proposed;
    if (this.syncing) return;
    // A sent request can authorize input while its inbound boundary is still
    // in flight. Never infer the requested size from that older parser grid.
    // An ended pane has no incoming resize to finish a previously sent claim.
    // Its warm reveal must still fit locally when the retained grid differs.
    const onGrid = proposed.cols === this.term.cols && proposed.rows === this.term.rows;
    if (!g.fit && !g.remote && (onGrid || (this.flow?.outputEndSupported && !this.flow.ended && this.geometryInputReady()))) {
      if (resizeGate.take(this) || !this.geometryInputReady()) this.sendResize(proposed);
      return;
    }
    this.applyMeasuredGrid(true);
  }
  refit(immediate = false) {
    count('terminal.refit');
    // A floating resize previews the frame while the PTY keeps its grid.
    // Refit once on release; fitting every pointer frame made WebKit spend
    // those frames rewrapping a continuously writing terminal.
    if (isFloating(this) && floating.resizing) return;
    // Pause refit storms during active divider/column drags; resizeGate.dragEnded()
    // refits held panes once at the final size (claimOnActivity still bypasses).
    if (document.body?.classList?.contains('dragging')) {
      resizeGate.allow(this);
      return;
    }
    if (this.chat?.active || !this.opened || !this.host.offsetWidth || !this.host.offsetHeight) return;
    if (!this.canClaimGeometry()) return;
    cancelAnimationFrame(this.raf);
    this.raf = 0;
    if (immediate) {
      if (this.term) {
        this._gridCache = null;
        this._hostRect = null;
        this.fit?.setMeasuredRect?.(null);
        this.applyMeasuredGrid(true);
      }
      return;
    }
    // Layout churn is coalesced into one frame; input requests its parser
    // fence immediately instead of waiting for this frame.
    this.raf = requestAnimationFrame(() => {
      if (!this.term || !this.host.offsetWidth || !this.host.offsetHeight) return;
      if (!this.canClaimGeometry()) return;
      this.applyMeasuredGrid();
    });
  }
  focusInput() { if (this.chat?.active) this.chat.focus(); else this.term?.focus(); onFocus(this.key); }
  focus() { bus.emit('terminal-will-focus', this.key); this.ensureOpen(); pool.touch(poolKey(this.id, this.hostID)); this.focusInput(); this.refit(); }
  // FT69-01: a program that reads the mouse gets the clicks (⌥ forces a
  // selection on the Mac, like xterm's).
  selectCjkWord(e) {
    const t = this.term;
    const sel = t?._core?._selectionService;
    if (!t || e.button !== 0 || (t._core?.coreMouseService?.areMouseEventsActive && !(sel ? sel.shouldForceSelection(e) : (isMac && e.altKey)))) return;
    const r = this.host.querySelector('.xterm-screen')?.getBoundingClientRect();
    if (!r?.width || !r.height) return;
    const col = Math.floor((e.clientX - r.left) / (r.width / t.cols)), y = Math.floor((e.clientY - r.top) / (r.height / t.rows));
    if (col < 0 || col >= t.cols || y < 0 || y >= t.rows) return;
    const b = t.buffer.active, row = b.viewportY + y, line = b.getLine(row);
    if (!line) return;
    const cell = b.getNullCell(), cells = [];
    for (let x = 0; x < t.cols; x++) { const c = line.getCell(x, cell); cells.push({ chars: c?.getChars() || '', width: c ? c.getWidth() : 1 }); }
    const w = cjkWordAt(cells, col);
    if (w) t.select(w.x, row, w.len);
  }
  copyOnSelect() {
    const t = this.term;
    if (!t?.hasSelection()) return;
    const text = this.tidySelection() ?? t.getSelection();
    if (!text) return;
    const clipWrite = typeof writeClipboard === 'function' ? writeClipboard(text) : navigator.clipboard.writeText(text);
    clipWrite.then(() => {
      if (copyOnSelectSaid) return;
      copyOnSelectSaid = true;
      toast('已复制选中内容（选中后自动复制已打开，可在设置 › 终端里关掉）');
    }, (e) => toast('复制失败：' + (e?.message || '浏览器不允许访问剪贴板'), 'warn'));
  }
  // FT69-02: an Agent pane's multi-line selection without the TUI layout, or
  // null when copying it as is (a plain shell, one line, nothing to drop).
  tidySelection() {
    const t = this.term;
    if (!this.isAgentPane || !t?.hasSelection()) return null;
    const raw = t.getSelection(), tidy = tidyAgentCopy(raw, t.getSelectionPosition()?.start.x || 0);
    return tidy === raw ? null : tidy;
  }
  // v1.10 截图粘贴, v1.5 「复制即引用」, v1.10 agent multi-line → bracketed
  onPaste(e) {
    // Only a paste into the xterm itself: the pane also holds the Agent
    // composer (delivery.js), whose textarea takes its own pastes.
    if (!this.host.contains(e.target)) return;
    // FT22-02: every pasted image of a type loomd takes, one after the other.
    const pick = pastedImages(e.clipboardData?.files);
    if (pick.images.length) {
      e.preventDefault();
      e.stopImmediatePropagation();
      if (pick.dropped) toast(tooManyImagesText(pick.dropped), 'warn');
      if (pick.unsupported) toast(unsupportedImagesText(pick.unsupported), 'warn');
      this.pasteImages(pick.images, e.clipboardData?.getData('text/plain'));
      return;
    }
    // AG-18: another image format alone used to paste nothing, silently.
    const hint = pasteImageHint([...(e.clipboardData?.items || [])].filter((it) => it.kind === 'file').map((it) => it.type), !!e.clipboardData?.getData('text/plain'));
    if (hint) {
      e.preventDefault();
      e.stopImmediatePropagation();
      toast(hint, 'warn');
      return;
    }
    if (this.pasteText(e.clipboardData?.getData('text/plain'))) {
      e.preventDefault();
      e.stopImmediatePropagation();
    }
  }
  // Pasted text from ⌘V or the pane menu's 「粘贴」. True when handled here;
  // false leaves a ⌘V to xterm, which pastes it as is. Image batches opt into
  // waiting for a confirmation; ordinary callers still get a boolean.
  pasteText(text, { confirmed = false, wait = false, valid = () => true } = {}) {
    if (!valid()) return true;
    if (!confirmed && typeof text === 'string') for (const fn of pasteWatchers) fn(this, text);
    const sel = this.ws === app.wsId && this.hostID === activeHostID() ? lastSelection(this.ctx) : null;
    const cwd = (!this.agent && this.info.unmanaged?.cwd) || this.info.cwdNow || this.info.cwd;
    if (this.isAgentPane && agentPaste && pasteMatchesSelection(text, sel)) {
      // 「复制即引用」 goes through delivery.js (v1.22 #6: queued while the
      // Agent works); it registers the handler, which keeps this module free
      // of that dependency.
      agentPaste(this.id, referenceFor(sel, cwd), sel);
      return true;
    }
    if (!confirmed) {
      const large = this.confirmLarge(text, { wait, valid });
      if (large) return large;
    }
    const clean = typeof text === 'string' ? stripPasteMarkers(text) : text;
    // BG126-01: a broadcast paste reaches the targets too, each wrapped by its
    // own mode (pasteForTarget), so each one is judged by that mode.
    const tab = broadcasts.size > 0 && !isFloating(this) && !this.isAgentPane && tabOf(this.ctx, this.key);
    const targets = tab && broadcasts.has(tab.id) ? selectBroadcastTargets(allTabInfos(tab), this.key).map((d) => panes.get(d.key)).filter(Boolean) : [];
    const guard = pasteGuard(clean, { ...pasteModes(this), agent: this.isAgentPane, guard: app.settings.pasteGuard !== false }, targets.map(pasteModes));
    if (guard?.trim !== undefined) { this.pasteRaw(guard.trim); return true; }
    if (guard) {
      const done = this.confirmPaste(clean, guard, tab, targets.length, { valid });
      if (wait) return done.then(() => true);
      done.catch((e) => toastError('粘贴文本失败：', e));
      return true;
    }
    const out = pasteDecision(text, this.agent ? sel : null, { agent: this.isAgentPane, cwd, bracketedMode: this.bracketedMode });
    if (out === null) {
      // xterm pastes as is (and wraps it itself in 2004 mode), without removing
      // an ESC[201~ in the text; such a paste goes through xterm sanitized.
      if (clean !== text) { this.pasteRaw(clean); return true; }
      return false;
    }
    this.sendInput(enc.encode(out));
    this.fanOut(out, { user: true, source: 'paste' });
    return true;
  }
  // TM-07: a paste over 1 MiB waits for a confirmation whatever the modes
  // (its echo can flood the terminal); lines are FT59-01's confirmPaste. True
  // when the paste is held (or dropped while another one is asked about).
  confirmLarge(text, { wait = false, valid = () => true } = {}) {
    if (this.pasteAsking) return wait ? this.pasteAsking.then(() => this.pasteText(text, { wait, valid })) : true;
    const big = pasteLarge(text);
    // Over the input limit the paste is refused anyway (sendNow says so).
    if (!big || big.bytes > INPUT_MAX) return false;
    const { targets } = this.broadcastTargets();
    const copies = targets.length ? `广播中，还会发送到另外 ${targets.length} 个终端。` : '';
    const size = `${(big.bytes / (1 << 20)).toFixed(1)} MiB`;
    const done = modal({ title: `粘贴 ${size} 文本？`, center: true, body: h('p', `内容有 ${size}（${big.lines} 行），回显可能刷屏一段时间。${copies}`),
      buttons: [{ label: '取消', value: false }, { label: '粘贴', value: true, primary: true }] }).then(async (yes) => {
      this.pasteAsking = null;
      if (yes !== true || this.released || !valid()) return true;
      const handled = await this.pasteText(text, { confirmed: true, wait: true, valid });
      if (!handled && !this.released && valid()) this.pasteRaw(text);
      return true;
    }).catch((e) => { toastError('粘贴文本失败：', e); return true; }).finally(() => {
      if (this.pasteAsking === done) this.pasteAsking = null;
    });
    this.pasteAsking = done;
    return wait ? done : true;
  }
  // xterm's own paste: CR line ends, wrapped by the mode in force right now,
  // fanned out by onData like a native ⌘V.
  pasteRaw(text) {
    this.markInputSource('paste');
    this.term.paste(text);
  }
  // FT59-01: a pane the paste reaches has no bracketed paste, so each line
  // would run there as it arrives (g.runs: this pane and/or broadcast
  // targets). The answer is applied to the panes as they are then: 2004 turned
  // on meanwhile brackets the paste, an exited pane gets nothing.
  async confirmPaste(text, g, tab, others, { valid = () => true } = {}) {
    const more = g.lines - g.preview.length;
    const here = g.runs.some((r) => r.pane === this);
    const away = g.runs.filter((r) => r.pane !== this).map((r) => r.pane.label());
    const names = away.length > 5 ? `${away.slice(0, 5).join('、')} 等 ${away.length} 个` : away.join('、');
    const choice = await modal({
      title: `粘贴 ${g.lines} 行到终端？`, center: true,
      body: h('div',
        h('p', (here ? `共 ${g.lines} 行，会逐行执行：这个终端里的程序没有开启括号粘贴，每行一到就运行。` : `共 ${g.lines} 行，这个终端里不会直接执行。`)
          + (others ? `广播中，另外 ${others} 个终端也会收到` + (away.length ? `，其中 ${away.length} 个没开括号粘贴，会逐行执行：${names}。` : '。') : '')),
        h('pre.paste-preview', { 'aria-label': `前 ${g.preview.length} 行` }, g.preview.join('\n') + (more > 0 ? `\n… 还有 ${more} 行` : ''))),
      buttons: [
        { label: '取消', value: null },
        { label: '作为一行粘贴', value: 'one', primary: true },
        { label: '逐行执行', value: 'run', danger: true },
      ],
    });
    if (!choice || !valid()) return;
    if (!this.term || this.info.alive === false) { toast('终端已退出，没有粘贴', 'warn'); return; }
    if (choice === 'one') { this.pasteRaw(g.oneLine); return; }
    noteBroadcastConfirmed(tab, others);
    this.pasteRaw(text);
  }
  // Uploaded in paste order within each batch. Reserve the whole batch's
  // delivery turn before awaiting: a later upload can finish first, but its
  // paths and mixed text wait. Keep this outside orderedInput.run: image
  // delivery itself uses that queue (writeTo / manual Agent quickSend).
  async pasteImages(files, text = '') {
    const hostID = this.hostID, wsID = this.info.ws, terminal = this.id, term = this.term;
    const run = this.agent?.run || '', engine = this.agent?.engine || this.info.unmanaged?.engine || '', session = this.agent?.session || this.info.unmanaged?.session?.id || '';
    let resolvedSession = session;
    const valid = () => {
      const curSession = this.agent?.session || this.info.unmanaged?.session?.id || '';
      return !this.released && this.term === term && this.hostID === hostID && this.id === terminal && this.info.ws === wsID
        && (this.agent?.run || '') === run && (this.agent?.engine || this.info.unmanaged?.engine || '') === engine
        && (resolvedSession ? (!session && !curSession) || curSession === resolvedSession : true)
        && this.info.alive !== false && (this.floating || (activeHostID() === hostID && app.wsId === wsID && panes.get(this.key) === this));
    };
    const checkTarget = () => {
      if (valid()) return true;
      toast('页面或终端已切换，图片和文字没有继续粘贴；请回到原终端重试', 'warn');
      return false;
    };
    const previous = this.imagePasteTail;
    let finish;
    this.imagePasteTail = new Promise((resolve) => { finish = resolve; });
    // Capture the authoritative native origin once, when this paste starts.
    // The chat endpoint only returns an identity when its full server-side
    // contract is valid. Later retries must never sample a replacement CLI.
    const origin = this.isAgentPane && (engine === 'claude' || engine === 'codex') ? (async () => {
      try {
        const page = await apiFor(hostID).terminalChat(terminal, { session, identity: 1 });
        const target = page.identity;
        if (!target) {
          if (!session && page.waiting) return { target: null };
          throw Error(page.waiting || '无法确认原 Agent 会话身份');
        }
        if ((target.run || '') !== run || target.engine !== engine || session && target.session !== session) throw Error('原 Agent 会话已切换');
        if (!resolvedSession && target.session) resolvedSession = target.session;
        return { target: { ...target } };
      } catch (e) { return { error: e.message }; }
    })() : Promise.resolve({ target: null });
    try {
      for (const file of files) {
        if (!file) continue;
        if (file.size > 10 << 20) { toast('图片超过 10 MiB，没有粘贴', 'warn'); continue; }
        if (!checkTarget()) return;
        let path;
        try {
          const r = await apiFor(hostID).pasteImage(file);
          if (typeof r?.path !== 'string' || !r.path) throw new Error('Argo 没有返回路径');
          path = r.path + ' ';
        } catch (e) { toastError('粘贴图片失败：', e); continue; }
        await previous;
        // The upload already succeeded. Do not strand its path when the target
        // changed before delivery; recovery still requires an explicit action.
        if (!valid()) {
          const error = '页面、终端或 Agent 已切换';
          this.recoverPastedMessage(path, error);
          if (text) this.recoverPastedMessage(text, error);
          return;
        }
        const result = await this.deliverPastedMessage(path, valid, origin);
        if (result?.cancelled) {
          if (text) this.recoverPastedMessage(text, result.error);
          return;
        }
        if (!checkTarget()) return;
      }
      await previous;
      // Keep text even when a single upload failed, in this batch's turn.
      if (!text || !checkTarget()) return;
      if (this.isAgentPane) {
        await this.deliverPastedMessage(text, valid, origin);
        checkTarget();
      }
      else {
        const handled = await this.pasteText(text, { wait: true, valid });
        if (!checkTarget()) return;
        if (!handled) this.pasteRaw(text);
        // Enqueue text and any earlier wheel/keyboard bytes before releasing this batch.
        this.wheelFrame.flush();
      }
    } catch (e) {
      toastError('粘贴图片失败：', e);
    } finally {
      await previous;
      finish(); // every failure/cancellation releases later batches
    }
  }
  // the image goes to loomd (PNG/JPEG/GIF/WebP ≤ 10 MiB), its path into the terminal.
  // ⌘V and the phone's 「截这一帧给 Agent」 both come here. The path is page
  // text, not keys: an Agent gets it through deliver() (queued while a dialog
  // or work holds it, so a 1/y in the path never answers a prompt, D69); a
  // plain terminal gets loomd's program write (BG222-01, BG235-01).
  async pasteImage(file) {
    if (file) return this.pasteImages([file]);
  }
  // This closure owns one uploaded path (or accompanying Agent text), never a
  // content-derived identity. A fresh paste always creates a fresh attempt.
  async deliverPastedMessage(text, valid, origin) {
    const hostID = this.hostID, terminal = this.id, agent = this.isAgentPane, run = this.agent?.run || '', attempt = newAttemptID();
    const { target, error: originError } = await origin;
    if (agent && originError) {
      this.recoverPastedMessage(text, originError);
      return;
    }
    let sending = false, completed = false;
    const send = async () => {
      if (sending || completed) return;
      if (!valid()) {
        const error = '页面、终端或 Agent 已切换';
        this.recoverPastedMessage(text, error);
        return { cancelled: true, error };
      }
      sending = true;
      let error = '';
      let programRefused = false;
      try {
        let ok;
        if (agent) {
          const result = await agentDeliver({ terminal, ...(run ? { run } : {}), hostID, text, source: 'paste-image', attempt, target, valid });
          ok = result.ok; error = result.error || '';
        } else {
          ok = await orderedWrite(terminal, (signal) => valid() ? apiFor(hostID).terminalWrite(terminal, text, { signal, attempt }) : false,
            (e) => {
              error = e.message;
              programRefused = (e?.code || e?.body?.code) === 'program_input';
              return true;
            }, hostID);
          if (ok && valid()) this.fanOut(text, { user: true, source: 'paste' });
        }
        if (ok) { completed = true; return; }
      } catch (e) { error = e.message; }
      finally { sending = false; }
      if (programRefused) {
        const reason = '终端里已启动 Agent，已取消普通终端写入';
        this.refreshCwd?.();
        this.recoverPastedMessage(text, reason);
        return { cancelled: true, error: reason };
      }
      toast(`图片粘贴消息未完成：${error || '请检查终端中的送达情况'} · ${text.replace(/\s+/g, ' ').slice(0, 100)}`, 'err', {
        action: { label: '重试这条消息', run: retry },
      });
    };
    const retry = async () => {
      // Reserve a new batch turn at the explicit click. Never nest this in
      // orderedInput.run: manual Agent delivery itself uses that input queue.
      const previous = this.imagePasteTail;
      let finish;
      this.imagePasteTail = new Promise(resolve => { finish = resolve; });
      try {
        await previous;
        if (activeHostID() !== hostID) { toast('消息所属主机已切换，消息未重试；请检查原终端中的送达情况', 'warn'); return; }
        await send();
      } finally { finish(); }
    };
    return send();
  }
  recoverPastedMessage(text, error) {
    toast(`图片粘贴消息未发送：${error}；请确认原会话后重新粘贴 · ${text.replace(/\s+/g, ' ').slice(0, 100)}`, 'err', {
      action: { label: '复制待发内容', run: () => copyText(text, '已复制待发内容，请确认会话后重新粘贴') },
    });
  }
  // Resolve the raw http(s) URL under a mouse event from the xterm buffer.
  // OSC 8 destinations come from the cell's URL id (never its visible label);
  // bare URLs come from findUrls on the logical wrapped line.
  urlAtEvent(ev) {
    const screen = this.host.querySelector('.xterm-screen');
    if (!screen || !this.term) return null;
    const r = screen.getBoundingClientRect();
    if (!r.width || !r.height) return null;
    const col = Math.floor((ev.clientX - r.left) / (r.width / this.term.cols));
    const vrow = Math.floor((ev.clientY - r.top) / (r.height / this.term.rows));
    if (col < 0 || vrow < 0 || col >= this.term.cols || vrow >= this.term.rows) return null;
    const buf = this.term.buffer.active;
    const folded = ev.target?.closest?.('.term-edits');
    const source = folded && ev.target.closest('[data-history-row]');
    if (folded && !source) return null;
    const row = source ? Number(source.dataset.historyRow) : buf.viewportY + vrow;
    const line = buf.getLine(row);
    if (!line) return null;
    const cell = line.getCell(col);
    const urlId = cell?.extended?.urlId;
    if (urlId) {
      // The xterm OSC link service keeps the hidden destination for the id.
      // It is private xterm state, so fail closed if the shape is unavailable.
      const uri = this.term._core?._oscLinkService?.getLinkData(urlId)?.uri;
      return isHttpUrl(uri) ? uri : null;
    }
    if (typeof line.translateToString === 'function' && !line.isWrapped && !buf.getLine(row + 1)?.isWrapped && !/https?:\/\//i.test(line.translateToString(true))) return null;
    const { str, offsetAt, onRow } = this.linkLine(row + 1);
    const index = offsetAt(col + 1, row + 1);
    if (index < 0) return null;
    const found = findUrls(str).find((u) => onRow(u) && u.start <= index && index < u.end);
    return found && isHttpUrl(found.url) ? found.url : null;
  }
  // FT69-03: Option+drag forces a selection only while the program reports
  // the mouse; otherwise it is a column selection. Runs in the host's capture
  // phase, before xterm reads the option on the same mousedown/mousemove.
  syncSelectMode(ev) {
    const mouse = !!this.term?._core?.coreMouseService?.areMouseEventsActive;
    const force = optionForcesSelection(isMac, mouse);
    if (this.term && this.term.options.macOptionClickForcesSelection !== force) this.term.options.macOptionClickForcesSelection = force;
    if (ev.altKey) {
      this.selectHint = selectDragHint(isMac, mouse);
      this.host.title = this.selectHint;
    } else if (this.selectHint) {
      if (this.host.title === this.selectHint) this.host.title = '';
      this.selectHint = '';
    }
  }
  linkGestureAllowed(ev) {
    if (ev.altKey) return false;
    if (isMac && ev.ctrlKey) return false; // Ctrl+click is the Mac secondary click
    const mod = isMac ? ev.metaKey : ev.ctrlKey;
    // Shift-only stays a selection gesture (extend selection; off the Mac it
    // also forces selection over a mouse-mode TUI). On the Mac that force is
    // Option (macOptionClickForcesSelection), already refused above.
    return !(ev.shiftKey && !mod);
  }
  // xterm has no mouseEventsRequireAlt option in the pinned version. Suppress
  // only the mouse reports generated by this link gesture, then restore after
  // the mouseup event dispatch. Shift-only, Alt, non-left, non-link and TUI
  // gestures are untouched; a drag that starts on a link is also an Argo
  // gesture and does not leak a mouse report into the child program.
  suppressMouseReportsForGesture() {
    if (this.suppressMouseReports) return;
    this.suppressMouseReports = true;
    const clear = () => {
      if (this.mouseReportCleanup !== clear) return;
      this.suppressMouseReports = false;
      this.mouseReportCleanup = null;
      document.removeEventListener('mouseup', onUp, true);
      this.host.removeEventListener('mousemove', onMove, true);
      window.removeEventListener('blur', onBlur, true);
    };
    // Clear after the event dispatch so xterm's document-level mouseup report
    // is also suppressed; a microtask can run between listeners.
    const onUp = () => setTimeout(clear, 0);
    const onMove = (ev) => { if (this.suppressMouseReports) ev.stopImmediatePropagation(); };
    const onBlur = () => clear();
    this.mouseReportCleanup = clear;
    document.addEventListener('mouseup', onUp, true);
    this.host.addEventListener('mousemove', onMove, true);
    window.addEventListener('blur', onBlur, true);
  }
  // Plain primary clicks and all direct modifier chords resolve the URL under
  // the same pointer here. xterm does not activate links under Shift
  // (selection), and its hover cache can be cleared by that same selection;
  // resolving from the buffer keeps the menu/direct route deterministic.
  // Alternate screen is not a reason to disable links: only actual mouse
  // reporting is suppressed for the link gesture.
  activateMouseLink(ev) {
    const down = this.linkDown;
    this.linkDown = null;
    if (ev.altKey || ev.button !== 0 || !down?.url || !this.linkGestureAllowed(ev)) return false;
    // A drag is a selection, not a link gesture; no provider action runs.
    if (Math.abs(ev.clientX - down.x) > 2 || Math.abs(ev.clientY - down.y) > 2) return false;
    const url = this.urlAtEvent(ev);
    // Down and up must resolve the same link; never reuse a stale hover or a
    // neighbouring link when the pointer crosses a boundary.
    if (!url || url !== down.url) return false;
    return this.activateHttpLink(url, ev, { keepPropagation: true });
  }
  // Bare URLs and OSC 8 destinations converge here. The raw OSC payload/text
  // (not the visible label) is the only destination; link-actions validates
  // http(s), owns the plain-click menu and modifier routing.
  // FT66-04: the host this pane's keyboard reaches now, '' when local.
  remoteHost() { return this.remote() ? this.info.remote.host : ''; }
  urlHint(url) {
    const host = this.remoteHost();
    return host && isLoopbackUrl(url) ? remoteLinkHint(host, { mac: isMac }) : terminalLinkHint({ native: inNativeShell(), mac: isMac, swap: !!app.settings.browserLinkSwap });
  }
  activateHttpLink(url, ev, extra = {}) {
    return handleTerminalLink(url, ev, {
      native: inNativeShell(), mac: isMac, swap: !!app.settings.browserLinkSwap,
      ctx: this.ctx, key: this.key, hostID: this.hostID, remoteHost: this.remoteHost(),
      focusTerminal: () => { this.focus(); return true; },
      ...extra,
    });
  }
  // Bounded logical-line context around row y (1-based): its text and the
  // cell of each UTF-16 unit, plus whether a complete range touches row y.
  linkLine(y) {
    const buf = this.term.buffer.active, cols = this.term.cols, row = y - 1, radius = 22;
    const lines = new Map();
    const lineAt = (r) => {
      if (!lines.has(r)) lines.set(r, buf.getLine(r));
      return lines.get(r);
    };
    // Center the fixed context on the queried physical row, never on the
    // configured scrollback. Cache probing and collection reads together.
    let top = row, bottom = row;
    for (let n = 0; n < radius && top > 0 && lineAt(top)?.isWrapped; n++) top--;
    for (let n = 0; n < radius && bottom + 1 < buf.length && lineAt(bottom + 1)?.isWrapped; n++) bottom++;
    const clippedStart = row - top === radius && top > 0 && !!lineAt(top)?.isWrapped;
    const clippedEnd = bottom - row === radius && bottom + 1 < buf.length && !!lineAt(bottom + 1)?.isWrapped;
    const parsedVersion = this.parsedVersion || 0;
    const baseY = buf.baseY ?? 0;
    let block = this._linkBlockCache;
    if (!block || block.buf !== buf || block.parsedVersion !== parsedVersion || block.cols !== cols
        || block.length !== buf.length || block.baseY !== baseY || block.top !== top || block.bottom !== bottom) {
      let str = '';
      const rowsMeta = [];
      const reusable = buf.getNullCell?.();
      for (let r = top; r <= bottom; r++) {
        const line = lineAt(r);
        if (!line) break;
        let s;
        if (typeof line.translateToString === 'function') {
          s = line.translateToString(false, 0, cols);
        } else {
          s = '';
          for (let x = 0; x < cols; x++) {
            const cell = reusable ? line.getCell(x, reusable) : line.getCell(x);
            if (!cell || cell.getWidth() === 0) continue;
            s += cell.getChars() || ' ';
          }
        }
        rowsMeta.push({ row: r, line, start: str.length, len: s.length });
        str += s;
      }
      const rowColsCache = new Map();
      const colsForRow = (m) => {
        let arr = rowColsCache.get(m.row);
        if (arr) return arr;
        arr = new Int32Array(m.len);
        const nullCell = buf.getNullCell?.();
        let pos = 0;
        for (let x = 0; x < cols && pos < m.len; x++) {
          const cell = nullCell ? m.line.getCell(x, nullCell) : m.line.getCell(x);
          if (!cell || cell.getWidth() === 0) continue;
          const ch = cell.getChars() || ' ';
          const col1 = x + 1;
          for (let k = 0; k < ch.length && pos < m.len; k++) arr[pos++] = col1;
        }
        rowColsCache.set(m.row, arr);
        return arr;
      };
      const rowAt = (offset) => {
        if (offset < 0 || offset >= str.length) return 0;
        let lo = 0, hi = rowsMeta.length - 1;
        while (lo <= hi) {
          const mid = (lo + hi) >> 1;
          const m = rowsMeta[mid];
          if (offset < m.start) hi = mid - 1;
          else if (offset >= m.start + m.len) lo = mid + 1;
          else return m.row + 1;
        }
        return 0;
      };
      const cellAt = (offset) => {
        if (offset < 0 || offset >= str.length) return undefined;
        let lo = 0, hi = rowsMeta.length - 1;
        while (lo <= hi) {
          const mid = (lo + hi) >> 1;
          const m = rowsMeta[mid];
          if (offset < m.start) hi = mid - 1;
          else if (offset >= m.start + m.len) lo = mid + 1;
          else {
            const x = colsForRow(m)[offset - m.start];
            return x ? { x, y: m.row + 1 } : undefined;
          }
        }
        return undefined;
      };
      const offsetAt = (x1, y1) => {
        const m = rowsMeta[y1 - 1 - top];
        if (!m || m.row !== y1 - 1) return -1;
        const arr = colsForRow(m);
        for (let i = 0; i < arr.length; i++) if (arr[i] === x1) return m.start + i;
        return -1;
      };
      const cells = new Proxy([], {
        get(_target, prop) {
          if (prop === 'length') return str.length;
          if (typeof prop === 'string') {
            const idx = Number(prop);
            if (Number.isInteger(idx) && idx >= 0 && idx < str.length) return cellAt(idx);
          }
          return undefined;
        },
      });
      block = { buf, parsedVersion, cols, length: buf.length, baseY, top, bottom, str, rowsMeta, rowAt, cellAt, offsetAt, cells };
      this._linkBlockCache = block;
    }
    const { str, cells, rowAt, cellAt, offsetAt } = block;
    const onRow = (t) => {
      const ay = rowAt(t.start), zy = rowAt(t.end - 1), rawEnd = t.rawEnd ?? t.end;
      if (!ay || !zy || ay > y || zy < y) return false;
      // Observed characters beside a range are its own token delimiters. Only
      // an untrimmed match crossing a clipped seam is incomplete, including
      // when URL punctuation trimming moved the visible end away from it.
      return !((clippedStart && t.start === 0) || (clippedEnd && rawEnd === str.length));
    };
    return { str, cells, rowAt, cellAt, offsetAt, onRow, bottom: bottom + 1, unclipped: !clippedStart && !clippedEnd && bottom - top <= radius };
  }
  // Row y's links: `now` (URLs, module links) and `all`, a promise of the
  // full list once the path tokens are checked (null when there are none).
  lineLinks(y, rangeEnd = y, ctx = this.linkLine(y)) {
    const { str, cells, rowAt, cellAt } = ctx;
    const onRow = rangeEnd > y
      ? (t) => {
          const ay = rowAt(t.start), zy = rowAt(t.end - 1);
          return ay > 0 && zy > 0 && ay <= rangeEnd && zy >= y;
        }
      : ctx.onRow;
    const urls = findUrls(str).filter(onRow).map((u) => ({
      text: u.url, range: { start: cellAt(u.start), end: cellAt(u.end - 1) }, decorations: { underline: true, pointerCursor: true },
      activate: () => {}, // capture route owns actions; xterm only hovers/underlines
      // EX1-08: what a plain click on it does, for the link hints.
      press: (ev) => this.activateHttpLink(u.url, ev), copy: u.url,
      hover: () => { this.host.title = this.urlHint(u.url); },
      leave: () => { this.host.title = ''; leaveImage(); },
    }));
    const extra = [];
    for (const fn of linkProviders) {
      let links = [];
      try { links = fn({ text: str, pane: this, ctx: this.ctx }) || []; } catch { links = []; }
      for (const l of links) {
        if (!l || !Number.isInteger(l.start) || !Number.isInteger(l.end)) continue;
        if (!onRow({ start: l.start, end: l.end })) continue;
        const a = cellAt(l.start), z = cellAt(l.end - 1);
        if (!a || !z) continue;
        extra.push({
          text: l.text, range: { start: a, end: z }, decorations: l.decorations || { underline: true, pointerCursor: true },
          activate: l.activate || (() => {}), hover: l.hover, leave: l.leave,
          press: l.activate, copy: l.text, // a provider without activate is hover-only: no hint
        });
      }
    }
    const now = [...urls, ...extra];
    const toks = findPathTokens(str.replace(/\s+$/, '')).filter(onRow);
    // FT80-01: commit ids loomd confirms come with the path links.
    const commits = terminalCommitLinks(this, str, cells, onRow);
    if (!toks.length && !commits) return { now, all: null };
    const paths = toks.length ? this.pathLinks(toks, cells) : Promise.resolve([]);
    return { now, all: Promise.all([paths, commits || []]).then(([p, c]) => [...now, ...p, ...c]) };
  }
  // TM-14: URLs (and module links) answer at once; path links follow after
  // one existence check for the whole line. xterm keeps a provider's latest
  // reply for the line and re-checks the pointer on each reply (Linkifier
  // _askForLink), so the second reply adds the paths. A second provider
  // would not help: xterm's own OSC 8 provider answers [] first, and a link
  // of a later provider then waits for every provider's reply.
  provideLinks(y, cb) {
    const { now, all } = this.lineLinks(y);
    // xterm stores a late reply as the current line's, so it is only sent
    // while this line is still the newest one asked about.
    const ask = this.linkAsk = (this.linkAsk || 0) + 1;
    cb(now.length ? [...now] : undefined);
    all?.then((list) => { if (list.length > now.length && this.linkAsk === ask) cb(list); });
  }
  // Every link of row y once the path checks are done.
  linksOf(y) { const { now, all } = this.lineLinks(y); return all || Promise.resolve(now); }
  // Path tokens of a line that exist, as xterm links.
  pathLinks(toks, cells) {
    const base = this.info.cwdNow || this.info.cwd;
    const files = toks.map((t) => {
      const abs = resolveTermPath(t.path, base, app.home);
      return abs ? { hostID: this.hostID, ws: this.ws, path: abs, terminal: this.id, ctx: this.ctx, line: t.line, column: t.col } : null;
    });
    return pathRoutes(files).then((routes) => toks.map((t, i) => this.buildPathLink(t, files[i], routes[i], cells[t.start], cells[t.end - 1])).filter(Boolean));
  }
  buildPathLink(t, file, route, start, end) {
    const abs = file?.path;
    if (!route || !start || !end) return null;
    const mod = (ev) => (isMac ? ev.metaKey : ev.ctrlKey);
    return {
      text: t.text,
      range: { start, end },
      decorations: { underline: true, pointerCursor: true },
      // FT3-02: a plain click opens the file menu; ⌘/Ctrl+click is the default action.
      activate: (ev) => { if (mod(ev)) openLocalPath(file); else openPathMenu(file, ev, route, () => this.focus()); },
      press: (ev) => openPathMenu(file, ev, route, () => this.focus()), copy: t.text,
      // FT31-02: a path with a line number shows a code peek instead of a tooltip.
      hover: (ev) => {
        // FT66-04: on another machine the path is only a same-named file
        // here; say so, and show no peek or preview of the local file.
        const host = this.remoteHost();
        if (host) { this.host.title = remotePathHint(host, abs, { mac: isMac, line: t.line }); return; }
        this.host.title = t.line && !isImage(abs) ? '' : `${isMac ? '⌘' : 'Ctrl'}+点击${route === 'preview' ? '预览' : '打开文件'} ${abs}${t.line ? ':' + t.line : ''}，单击打开菜单`;
        if (isImage(abs)) hoverImage(ev, file); else hoverPath(ev, file, route);
      },
      leave: () => { this.host.title = ''; leaveImage(); leavePath(); },
    };
  }
  // EX1-08: the links a click could open in the visible rows, for the link
  // hints (termhints.js): OSC 8 destinations first (xterm's own provider
  // answers a click before ours), then provideLinks row by row, the hover's
  // own recognition. Never reads the scrollback outside the viewport. A row
  // whose async check (path stat, commit probe) is still out after `wait` ms
  // adds nothing. → {links, view: {top, bottom}} in 1-based buffer rows.
  async visibleLinks(wait = 1500) {
    const term = this.term;
    if (!term) return { links: [], view: null };
    const buf = term.buffer.active;
    const view = { top: buf.viewportY + 1, bottom: Math.min(buf.length, buf.viewportY + term.rows) };
    const osc = this.oscLinks(view);
    const syncLinks = [];
    const pathGroups = [];
    const commitItems = [];
    const legacyCommitPromises = [];
    const canBatchCommits = typeof findCommitTokens === 'function' && typeof probeCommits === 'function';
    for (let y = view.top; y <= view.bottom; y++) {
      const ctx = this.linkLine(y);
      const end = ctx.unclipped ? Math.min(view.bottom, ctx.bottom) : y;
      const { str, cells, rowAt, cellAt } = ctx;
      const onRow = end > y
        ? (t) => {
            const ay = rowAt(t.start), zy = rowAt(t.end - 1);
            return ay > 0 && zy > 0 && ay <= end && zy >= y;
          }
        : ctx.onRow;
      for (const u of findUrls(str)) {
        if (!onRow(u)) continue;
        syncLinks.push({
          text: u.url, range: { start: cellAt(u.start), end: cellAt(u.end - 1) }, decorations: { underline: true, pointerCursor: true },
          activate: () => {},
          press: (ev) => this.activateHttpLink(u.url, ev), copy: u.url,
          hover: () => { this.host.title = this.urlHint(u.url); },
          leave: () => { this.host.title = ''; leaveImage(); },
        });
      }
      for (const fn of linkProviders) {
        let links = [];
        try { links = fn({ text: str, pane: this, ctx: this.ctx }) || []; } catch { links = []; }
        for (const l of links) {
          if (!l || !Number.isInteger(l.start) || !Number.isInteger(l.end)) continue;
          if (!onRow({ start: l.start, end: l.end })) continue;
          const a = cellAt(l.start), z = cellAt(l.end - 1);
          if (!a || !z) continue;
          syncLinks.push({
            text: l.text, range: { start: a, end: z }, decorations: l.decorations || { underline: true, pointerCursor: true },
            activate: l.activate || (() => {}), hover: l.hover, leave: l.leave,
            press: l.activate, copy: l.text,
          });
        }
      }
      const toks = findPathTokens(str.replace(/\s+$/, '')).filter(onRow);
      if (toks.length) pathGroups.push({ toks, ctx });
      if (canBatchCommits) {
        for (const t of findCommitTokens(str)) {
          if (onRow(t)) commitItems.push({ tok: t, ctx });
        }
      } else {
        const c = terminalCommitLinks(this, str, cells, onRow);
        if (c) legacyCommitPromises.push(c);
      }
      if (end > y) y = end;
    }
    const asyncBatches = [];
    if (pathGroups.length) {
      if (Object.hasOwn(this, 'pathLinks')) {
        for (const g of pathGroups) asyncBatches.push(this.pathLinks(g.toks, g.ctx.cells));
      } else {
        const base = this.info.cwdNow || this.info.cwd;
        const flatToks = [];
        const flatFiles = [];
        const flatCtxs = [];
        for (const g of pathGroups) {
          for (const t of g.toks) {
            const abs = resolveTermPath(t.path, base, app.home);
            flatToks.push(t);
            flatCtxs.push(g.ctx);
            flatFiles.push(abs ? { hostID: this.hostID, ws: this.ws, path: abs, terminal: this.id, ctx: this.ctx, line: t.line, column: t.col } : null);
          }
        }
        asyncBatches.push(pathRoutes(flatFiles).then((routes) => flatToks.map((t, i) => {
          const ctx = flatCtxs[i];
          return this.buildPathLink(t, flatFiles[i], routes[i], ctx.cellAt(t.start), ctx.cellAt(t.end - 1));
        }).filter(Boolean)));
      }
    }
    if (commitItems.length) {
      const run = this.agent?.run || this.info?.agent?.run;
      const src = { hostID: this.hostID, ws: this.ws, dir: this.info.cwdNow || this.info.cwd, ctx: this.ctx, ...(run ? { run } : {}) };
      const unique = [...new Set(commitItems.map((it) => it.tok.text))];
      const limit = typeof MAX_COMMITS === 'number' && MAX_COMMITS > 0 ? MAX_COMMITS : 60;
      const chunks = [];
      for (let i = 0; i < unique.length; i += limit) chunks.push(probeCommits(src, unique.slice(i, i + limit)));
      asyncBatches.push(Promise.all(chunks).then((maps) => {
        const found = new Map();
        for (const m of maps) for (const [k, v] of m) found.set(k, v);
        const out = [];
        for (const { tok: t, ctx } of commitItems) {
          const c = found.get(t.text);
          if (!c) continue;
          const start = ctx.cellAt(t.start), end = ctx.cellAt(t.end - 1);
          if (!start || !end) continue;
          out.push({
            text: t.text,
            range: { start, end },
            decorations: { underline: true, pointerCursor: true },
            activate: (ev) => openCommitMenu(c, ev, src, () => this.focus()),
            press: (ev) => openCommitMenu(c, ev, src, () => this.focus()), copy: c.sha,
            hover: () => { this.host.title = `${commitHint(c)}，单击打开菜单`; },
            leave: () => { this.host.title = ''; },
          });
        }
        return out;
      }, () => []));
    }
    for (const p of legacyCommitPromises) asyncBatches.push(p);
    let asyncLinks = [];
    if (asyncBatches.length) {
      let timer = 0;
      const late = new Promise((resolve) => { timer = setTimeout(() => resolve([]), wait); });
      const lists = await Promise.all(asyncBatches.map((p) => Promise.race([p, late])));
      clearTimeout(timer);
      asyncLinks = lists.flat();
    }
    return { links: [...osc, ...syncLinks, ...asyncLinks], view };
  }
  // OSC 8 links in the visible rows: one per run of cells with the same
  // link id (a wrapped run continues on the next row); http(s) only, like
  // the click (urlAtEvent).
  oscLinks(view) {
    const buf = this.term.buffer.active;
    const service = this.term._core?._oscLinkService;
    if (!service) return [];
    const out = [];
    let run = null;
    const reusable = buf.getNullCell?.();
    for (let y = view.top; y <= view.bottom; y++) {
      const line = buf.getLine(y - 1);
      if (!line) continue;
      if (run && !line.isWrapped) run = null;
      for (let x = 0; x < this.term.cols; x++) {
        const cell = reusable ? line.getCell(x, reusable) : line.getCell(x);
        if (!cell || cell.getWidth() === 0) continue;
        const id = (typeof cell.hasExtendedAttrs !== 'function' || cell.hasExtendedAttrs()) ? (cell.extended?.urlId || 0) : 0;
        if (run && run.id === id) { run.link.range.end = { x: x + 1, y }; continue; }
        run = null;
        if (!id) continue;
        const uri = service.getLinkData(id)?.uri;
        if (!isHttpUrl(uri)) continue;
        run = { id, link: { text: uri, range: { start: { x: x + 1, y }, end: { x: x + 1, y } }, press: (ev) => this.activateHttpLink(uri, ev), copy: uri } };
        out.push(run.link);
      }
    }
    return out;
  }
  deactivate() { leaveImage(); leavePath(true); }
  dispose({ closed = false } = {}) { const dropDraft = !!arguments[0]?.dropDraft; switchTimings.forget(this); bus.emit('terminal-disposed', { hostID: this.hostID, id: this.id, closed, dropDraft }); this.cancelGeometryInput(); cancelAnimationFrame(this.raf); this.raf = 0; cancelAnimationFrame(this.scrollStatusFrame); this.scrollStatusFrame = 0; if (fontGesture === this) { fontGesture = null; resizeGate.dragEnded(); } floating?.forget(this); this.released = true; if (this._headUpdaters) this._headUpdaters.length = 0; this.inputHold.drop(); this.chat?.dispose({ saveDraft: !dropDraft }); this.mask?.dispose(); if (this.hintTimer && typeof clearTimeout === 'function') clearTimeout(this.hintTimer); this.hintTimer = 0; if (this._webglRetryTimer && typeof clearTimeout === 'function') clearTimeout(this._webglRetryTimer); this._webglRetryTimer = 0; if (this._webglStableTimer && typeof clearTimeout === 'function') clearTimeout(this._webglStableTimer); this._webglStableTimer = 0; clearTimeout(this.resyncTimer); clearTimeout(this.linkTimer); this.linkTimer = 0; if (typeof checkPanes !== 'undefined') checkPanes.delete(this); this.unwatchSetup?.(); this.unwatchSetup = null; this.mouseReportCleanup?.(); this.endPointerDrag(); this.cancelCwdObservation(); leaveImage(); leavePath(true); this.rail?.dispose(); closeTerminalSearch(this); closeTermHints(this); this.flow?.closed(); this.sock?.close(); this.handoff?.close(); this.handoff = null; this.blocks?.reset(); this.dropWebgl(); this.unbindTermTheme?.(); this.unbindTermTheme = null; this._hostRect = null; this._linkBlockCache = null; this.fit?.setMeasuredRect?.(null); this.term?.dispose(); this.term = null; this.fit = null; this.flow = null; this.searchAddon = null; this.el.remove(); const mine = panes.bound(this.hostID); if (mine.get(this.key) === this) mine.delete(this.key); pool.delete(poolKey(this.id, this.hostID)); forgetTerm(this.id, this.hostID); termBatch.drop(this); if (typeof bg !== 'undefined') { bg.shown.delete(this); if (bg.started.delete(this) && typeof bgPump === 'function') bgPump(); } if (typeof syncRemotePoller === 'function') syncRemotePoller(); }
}
registerPaneType('terminal', { create: (leaf, _ctx, opts = {}) => {
  const info = app.terms.get(leaf.id);
  if (!info) return null;
  const p = new TerminalPane(info, opts);
  pool.add(poolKey(info.id, p.hostID), p);
  if (!opts.deferPump) bgPump();
  return p;
} });

// agent states (v1.10: working|waiting|error|done|interrupted|idle), team
// member statuses (active|waiting|complete|error|stopped|pending) and pane
// states (exited, unknown = link to the dev machine unknown) → indicator shape
const STATUS_CLASS = { working: 'active', done: 'complete', 'unread-done': 'complete', seen: 'seen', background: 'complete', interrupted: 'interrupted', idle: 'idle',
  active: 'active', running: 'active', pending: 'active', queued: 'active', waiting: 'waiting', complete: 'complete', error: 'error', stopped: 'idle', unknown: 'unknown', exited: 'exited' };
export const stClass = (s) => STATUS_CLASS[s] || 'idle';
export function stIcon(s) {
  const shape = statusShape(stClass(s), s);
  return shape ? [icon(shape)] : [];
}
// One status indicator element (Orca/Persona: spinner / question / filled unread check / muted seen check / pause / red triangle / grey dot).
export function statusEl(s, { sm = false, label } = {}) {
  const extra = s === 'unread-done' ? '.unread-done' : s === 'background' ? '.background' : '';
  return h('span.st' + (sm ? '.sm' : '') + '.' + stClass(s) + extra, { role: label ? 'img' : undefined, 'aria-label': label || undefined, 'aria-hidden': label ? undefined : 'true' }, ...stIcon(s));
}
export { statusText }; // the one table lives in status-words.js (FT112-01)
export { stateLabel };

export function shortPath(p) {
  if (!p) return '';
  const ws = app.ws;
  let best = null;
  for (const r of ws?.roots || []) if ((p === r.path || p.startsWith(r.path + '/')) && (!best || r.path.length > best.path.length)) best = r;
  if (best) return (contextLabel(ws, 'root:' + best.path).name || best.name) + (p.length > best.path.length ? p.slice(best.path.length) : '');
  return app.home && (p === app.home || p.startsWith(app.home + '/')) ? '~' + p.slice(app.home.length) : p;
}

// v1.10 「未读加粗，聚焦后清除」
function markSeen(p) {
  if (!p.agent) {
    p.cmdNews = null;
    if (p.info.unmanaged?.unread) {
      if (p.info.unmanaged.state === 'done') p.rail?.armHint();
      markTerminalSeen(p.info, p.hostID);
    }
    renderTabs(); return;
  }
  const c = p.card();
  if (!c) return;
  if (c.state === 'done') p.rail?.armHint(); // FT2-05 「↑ 从本轮开头读」
  markAgentSeen(c, p.hostID);
  renderTabs();
}
function onFocus(key) {
  const p = floating?.hasFocus() && floating.pane?.key === key ? floating.pane : panes.get(key);
  const activeNow = typeof windowActive === 'function'
    ? windowActive(p)
    : (() => {
        if (typeof document === 'undefined' || document.hidden) return false;
        if (!(typeof document.hasFocus !== 'function' || document.hasFocus() || (typeof nativeWindowKey !== 'undefined' && nativeWindowKey === true))) return false;
        const isFloat = !!p && (
          (typeof floating !== 'undefined' && floating?.pane === p)
          || (typeof isFloating === 'function' && isFloating(p))
          || (typeof floating !== 'undefined' && !!floating?.owns?.(p))
          || p.floating === true
        );
        if (isFloat) return typeof floating === 'undefined' || !floating || typeof floating.visible !== 'function' || !!floating.visible(p);
        return !(typeof centerOccluded === 'function' ? centerOccluded() : (() => {
          const m = document.getElementById?.('main'), o = document.getElementById?.('overview');
          if (o && o === m) return false;
          return !!m?.classList?.contains?.('settings-active') || !!(o && !o.hidden);
        })());
      })();
  if (isFloating(p)) {
    p.el.classList.add('focused');
    if (activeNow && p.unread?.()) markSeen(p);
    bus.emit('terminal-focus', key);
    return;
  }
  const s = spaces.get(p?.ctx);
  if (!s) return;
  const shownTab = activeTab();
  if (p.ctx === cur() && shownTab && zoomKey(shownTab) && zoomKey(shownTab) !== key) exitPaneZoom(shownTab, key); // focus went to a hidden pane: show it and hand the keyboard to it
  s.order = [key, ...s.order.filter((x) => x !== key)];
  if (p.kind === 'terminal') {
    const recent = recentTerms.bound(p.hostID);
    recent.set('all', noteFocus(recent.get('all') || [], { ws: p.ws, ctx: p.ctx, id: p.id }));
  }
  const tab = tabOf(p.ctx, key);
  if (tab && tab.focus !== key) { tab.focus = key; (typeof saveUi === 'function' ? saveUi : saveUiNow)(); renderTabs(); }
  $$('.pane.focused', s.el).forEach((x) => x.classList.toggle('focused', x.dataset.pane === key));
  p.el.classList.add('focused');
  if (activeNow && p.unread?.()) markSeen(p);
  bus.emit('terminal-focus', key);
}

// ---------- command blocks (docs/api.md v1.22) ----------
// The pane the shortcuts act on: the focused one, else the current tab's.
export function focusedPane() {
  if (floating?.hasFocus()) return floating.pane;
  if (pendingNewTab?.selected && pendingNewTab.ctx === cur()) return null;
  const side = panes.get(spaces.get(cur())?.order[0]);
  // The native view owns the keyboard without moving the page's DOM focus.
  if (side?.hasNativeFocus?.()) return side;
  const key = document.activeElement?.closest?.('.pane')?.dataset?.pane;
  if (key && panes.get(key)?.blocks) return panes.get(key);
  const t = T();
  const tab = t?.tabs.find((x) => x.id === t.active);
  return (tab && panes.get(tab.focus || leafKeys(tab.tree)[0])) || null;
}
export function centerOccluded() {
  if (typeof document === 'undefined') return false;
  const mainEl = document.getElementById?.('main');
  const overviewEl = document.getElementById?.('overview');
  // A fixture whose getElementById returns the same node for every id is not
  // a real Overview layer over #center.
  if (overviewEl && overviewEl === mainEl) return false;
  return !!mainEl?.classList?.contains?.('settings-active') || !!(overviewEl && !overviewEl.hidden);
}
// Unified "this page is actively showing and visible" check for automatic
// seen marking: visible page, focused window (or the Mac shell's key state),
// and no Overview/Settings layer hiding #center. A visible floating pane sits
// above Overview (z-index 18 > 15) and outside #center, so it is exempt from
// that center occlusion.
export function windowActive(pane = null) {
  if (typeof document === 'undefined' || document.hidden) return false;
  const focused = typeof document.hasFocus !== 'function' || document.hasFocus() || (typeof nativeWindowKey !== 'undefined' && nativeWindowKey === true);
  if (!focused) return false;
  const isFloat = !!pane && (
    (typeof isFloating === 'function' && isFloating(pane))
    || (typeof floating !== 'undefined' && !!floating?.owns?.(pane))
    || pane.floating === true
  );
  const floatVisible = isFloat && (typeof floating === 'undefined' || !floating || typeof floating.visible !== 'function' || !!floating.visible(pane));
  return isFloat ? floatVisible : !centerOccluded();
}
export function visibleFocusedPane() {
  if (floating?.hasFocus()) return floating.pane;
  if (centerOccluded()) return null;
  return focusedPane();
}
async function copyText(text, msg = '已复制') {
  try {
    await (typeof writeClipboard === 'function' ? writeClipboard(text) : navigator.clipboard.writeText(text));
    toast(msg);
    return true;
  } catch { toast('复制失败：浏览器不允许访问剪贴板', 'err'); return false; }
}

// ---------- recently closed terminals + output export (docs/api.md v1.41) ----------
// The list is page-owned, one localStorage key next to the workspace layout.
// Only an explicit user close calls recordClosedPane (close button, shortcut,
// menu, or closing a tab whose process already exited). Workspace switches,
// restore and LRU eviction unload panes without ever reaching this path.
const closedKey = (ws, hostID) => storageSlot('loom.closed', hostID, ws);
const readClosed = (ws = app.wsId, hostID = activeHostID()) => (ws ? normalizeClosed(store.get(closedKey(ws, hostID), [])) : []);
function writeClosed(list, ws = app.wsId, hostID = activeHostID()) { if (ws) store.set(closedKey(ws, hostID), list); }

function closeRecordOf(p, key) {
  const u = p.info?.unmanaged || p.info?.unmanagedExited;
  const a = p.info?.agent;
  const source = a ? a.source : u?.session?.source;
  const card = a ? app.agents.get(a.run) : null;
  const kind = a ? 'agent' : u?.engine ? 'unmanaged' : 'shell';
  const tab = tabOf(p.ctx, key);
  const cwd = p.info?.cwdNow || p.info?.cwd || '';
  return {
    kind, context: p.ctx || '', cwd, title: p.label(), pinned: p.info?.pinned === true, pane: key,
    tabId: tab?.id || null, placement: tab ? placementOf(tab.tree, key) : null,
    tabIndex: tab ? ctxUi(p.ctx).tabs.indexOf(tab) : null,
    engine: a?.engine || u?.engine || '',
    profile: a?.profile || u?.name || '',
    session: a?.session || u?.session?.id || '',
    ...(source ? { source } : {}),
    run: a?.run || '',
    // Leader mode is restorable through POST /api/sessions/{id}/resume. A fork
    // or race membership is not: record it only so the reopen can say so.
    leader: a?.leader === true || card?.leader === true,
    fork: a?.fork || card?.fork?.run || '',
    race: raceOfRun(app.agents.values(), a?.run || ''),
    closedAt: new Date().toISOString(),
  };
}
function recordClosedPane(p, key, rec = closeRecordOf(p, key), ws = app.wsId, hostID = p.hostID) {
  writeClosed(recordClosed(readClosed(ws, hostID), rec), ws, hostID);
}
// A deleted workspace's ended terminals (FT15-01): records built from the
// delete plan, kept under that workspace for when it is restored. Several
// are one batch (FT46-01): one row, reopened together, one of the 20 places.
export function recordClosedTerminals(ws, recs, hostID = activeHostID()) {
  const batch = recs.length > 1 ? newClosedId() : '';
  let list = readClosed(ws, hostID);
  for (const rec of [...recs].reverse()) list = recordClosed(list, batch ? { ...rec, batch, why: 'workspace' } : rec);
  writeClosed(list, ws, hostID);
}
// By entry id: members of one batch may share an identity key (two shells at
// the same cwd). Records written before ids existed fall back to the key.
function forgetClosed(rec, ws = app.wsId, hostID = activeHostID()) {
  if (!ws) return;
  const key = recordKey(rec);
  writeClosed(readClosed(ws, hostID).filter((x) => (rec.id ? x.id !== rec.id : recordKey(x) !== key)), ws, hostID);
}

const closedKindLabel = (r) => (r.kind === 'shell' ? '终端' : r.kind === 'unmanaged' ? `${cliLabel(r.profile || r.engine)}（未托管）` : `${cliLabel(r.profile)} Agent`);

// FT46-02: other pane kinds add their own 最近关闭 entries (browser.js: web
// tabs) and take ⌘⇧T while one of their panes has the focus.
const closedSections = [];
const reopenHandlers = [];
export const addClosedSection = (fn) => { closedSections.push(fn); };
export const addReopenHandler = (fn) => { reopenHandlers.push(fn); };

const closedRow = (rec, onclick) => h('button.list-row.session-row.closed-row', {
  type: 'button', role: 'listitem', 'aria-label': `${rec.title || basename(rec.cwd)}，${shortCwd(rec.cwd)}，${whenText(rec.closedAt)}`,
  title: `${rec.title || ''}\n${rec.cwd}\n关闭于 ${fullText(rec.closedAt)}`, onclick,
},
  h('span.closed-logo', rec.kind === 'shell' ? icon('terminal') : cliLogo(rec.profile || rec.engine, rec.engine)),
  h('span.session-main', h('span.nm', rec.title || basename(rec.cwd)), h('span.sub', `${closedKindLabel(rec)} · ${shortCwd(rec.cwd)}`)),
  timeTag(rec.closedAt, { cls: '.session-time' }));
const batchName = (g) => `${g.recs.length} 个终端 · ${BATCH_WHY[g.why] || '批量关闭'}`;
// The head of 最近关闭 as the empty-tab button names it.
const closedHeadName = (g) => (g.recs.length > 1 ? batchName(g) : g.recs[0].title || basename(g.recs[0].cwd));

// A batch is one row (reopen all) with a disclosure that lists its members,
// each reopened on its own (FT46-01).
function openRecentlyClosed() {
  if (!app.wsId) return false;
  const groups = groupClosed(readClosed());
  let ctl = null;
  const pick = (fn) => () => { ctl?.close(null); fn(); };
  const extra = closedSections.map((fn) => fn(() => ctl?.close(null))).filter(Boolean);
  if (!groups.length && !extra.length) { toast('没有最近关闭的终端'); return false; }
  const rows = h('div.session-list', { role: 'list', 'aria-label': '最近关闭的终端' });
  for (const g of groups) {
    if (g.recs.length === 1) { rows.append(closedRow(g.recs[0], pick(() => reopenClosed(g.recs[0])))); continue; }
    const names = g.recs.map((r) => r.title || basename(r.cwd)).join('、');
    const members = h('div.closed-members', { role: 'list', hidden: true, 'aria-label': batchName(g) },
      g.recs.map((r) => closedRow(r, pick(() => reopenClosed(r)))));
    const toggle = h('button.icon-btn.closed-expand', {
      type: 'button', 'aria-expanded': 'false', 'aria-label': `展开这 ${g.recs.length} 个`, title: '展开，单独重新打开其中一个',
      onclick: () => {
        const open = members.hidden;
        members.hidden = !open;
        toggle.setAttribute('aria-expanded', String(open));
        toggle.setAttribute('aria-label', `${open ? '收起' : '展开'}这 ${g.recs.length} 个`);
      },
    }, icon('chevronDown'));
    rows.append(h('div.closed-batch', { role: 'listitem' },
      h('div.closed-batch-head',
        h('button.list-row.session-row.closed-row', {
          type: 'button', 'aria-label': `重新打开这 ${g.recs.length} 个：${names}，${whenText(g.recs[0].closedAt)}`,
          title: `${names}\n关闭于 ${fullText(g.recs[0].closedAt)}`, onclick: pick(() => reopenBatch(g)),
        },
          h('span.closed-logo', icon('restore')),
          h('span.session-main', h('span.nm', batchName(g)), h('span.sub', names)),
          timeTag(g.recs[0].closedAt, { cls: '.session-time' })),
        toggle),
      members));
  }
  modal({
    title: extra.length ? '最近关闭' : '最近关闭的终端',
    body: extra.length ? h('div', groups.length ? rows : null, ...extra) : rows,
    buttons: [{ label: '关闭', value: null }],
    init: (c) => { ctl = c; },
  });
  return true;
}

// ⌘⇧T reopens the newest entry: a whole batch when it is one.
function reopenLastClosed() {
  const [g] = groupClosed(readClosed());
  if (!g) { toast('没有最近关闭的终端'); return false; }
  return g.recs.length > 1 ? reopenBatch(g) : reopenClosed(g.recs[0]);
}

// A pane for a terminal the server just created or resumed; false when the
// page already shows it (rebuilt while the request ran, BH2-06).
function adoptReopened(info, ctx) {
  info = withHost(info);
  if (panes.has(termKey(info.id))) return false;
  app.terms.set(info.id, info);
  termCtx.set(info.id, ctx);
  const p = PANE_TYPES.get('terminal').create({ k: 'terminal', id: info.id });
  panes.set(p.key, p);
  return true;
}

function placeReopened(info, ctx, rec) {
  // The terminal list may already show it: focus that pane, never a second copy.
  if (!adoptReopened(info, ctx)) { focusTerminal(info.id); return; }
  const key = termKey(info.id);
  const c = ctxUi(ctx);
  const tab = rec.tabId ? c.tabs.find((t) => t.id === rec.tabId) : null;
  const tree = tab ? reinsert(tab.tree, rec.placement, { k: 'terminal', id: info.id }) : null;
  if (tab && tree) { tab.tree = tree; tab.focus = key; c.active = tab.id; }
  else {
    // A batch member reopened on its own (expanded row, or a retry after a
    // partial batch reopen) goes back to its recorded tab position.
    const free = rec.slot && rec.tabId && !c.tabs.some((t) => t.id === rec.tabId);
    const next = { id: free ? rec.tabId : 'tab-' + info.id, tree: { k: 'terminal', id: info.id }, focus: key };
    c.tabs.splice(rec.slot ? slotIndex(c.tabs.map((t) => t.id), rec.slot.prev) : reopenIndex(rec, c.tabs.length), 0, next);
    c.active = next.id;
  }
  saveUiNow();
  renderContext(ctx);
  renderTabs();
  // focusTerminal switches context when the record belonged to another one.
  focusTerminal(info.id);
  bus.emit('terminals-changed');
}

const reopenCtx = (rec) => (rec.context && contextExists(app.ws, rec.context) ? rec.context : contextOf(app.ws, rec.cwd) || cur());
// A shell is a new process in the recorded cwd (the old one is gone). An
// Agent resumes its recorded native session in the recorded profile; when
// that session is gone the user gets an explicit error and no empty session.
// Resolves to {info} (the record is consumed: the server already created it,
// even if the page moved on, so a shell is never offered twice), {running,
// error} for a 409 naming the terminal that already runs it, or {error}.
async function startReopen(rec, ws, ctx, hostID = activeHostID()) {
  const hostApi = apiFor(hostID);
  if (rec.kind !== 'shell' && !rec.session) {
    return { missing: true, error: `${rec.kind === 'agent' ? '这个 Agent' : '这个未托管 Agent'}没有可恢复的原生会话` };
  }
  // Only a plain terminal's explicit user name is restored here. Managed
  // Agents keep the resume API's trusted manifest inheritance; a saved
  // automatic label (including old records without pinned) is never pinned.
  const title = rec.kind !== 'agent' && rec.pinned === true
    && typeof rec.title === 'string' && rec.title.trim() ? { title: rec.title } : {};
  try {
    const info = rec.kind === 'shell'
      ? await hostApi.createTerminal({ ws, cwd: rec.cwd, context: ctx, ...title, ...size() })
      : await hostApi.resumeSession(rec.session, {
        // Cached display metadata is not a new launch choice. The server
        // restores the trusted session's profile and LD mode together.
        ws, engine: rec.engine, ...(rec.source ? { source: rec.source } : {}), profile: '', context: ctx, ...title, ...size(),
      });
    forgetClosed(rec, ws, hostID);
    return { info: withHost(info, hostID) };
  } catch (e) {
    return { running: e.status === 409 ? e.body?.terminal || '' : '', error: errorLine(e), err: e };
  }
}

// The list button and the shortcut can be pressed twice before the first
// request returns; one reopen (or batch) at a time, never two shells.
let reopening = false;
async function reopenClosed(rec) {
  // The host and workspace the reopen began on: every request goes to that
  // host and the closed record is taken out of that place's list (S2/S3).
  const focus = focusRef();
  const ws = focus.wsID;
  if (!ws || !rec || reopening) return false;
  reopening = true;
  try {
    const ctx = reopenCtx(rec);
    if (!ctx) { toast('原目录已不在这个工作区，无法重新打开', 'err'); return false; }
    const r = await startReopen(rec, ws, ctx, focus.hostID);
    if (r.missing) { toast(r.error + '，无法重新打开', 'warn'); return false; }
    if (!stillFocused(focus)) return false;
    if (!r.info) {
      // Already running in another terminal: go there instead of a second CLI.
      if (r.running && focusTerminal(r.running)) {
        toast('这个会话已在运行，已切到它的终端');
        forgetClosed(rec, ws, focus.hostID);
        return true;
      }
      toastError(`${rec.kind === 'shell' ? '重新打开' : '恢复会话'}失败：`, r.err);
      return false;
    }
    forgetClosed(rec, ws, focus.hostID);
    if (!stillFocused(focus)) return false;
    placeReopened(r.info, ctx, rec);
    if (rec.kind !== 'shell') {
      bus.emit('agents-changed');
      // The resume API restores the native conversation, not the task/fork
      // relationships; say so instead of silently presenting a standalone Agent.
      if (rec.race || rec.fork) toast('已作为独立 Agent 恢复，不再属于同题比较/分叉');
    }
    return true;
  } finally {
    reopening = false;
  }
}

// FT16-02: 「续接并送达」 in the queue dialog of an Agent whose terminal was
// closed or exited: resume its session; the new run takes the queue over.
export function resumeRun(run, fallback = null) {
  const open = [...panes].find(([, p]) => p.kind === 'terminal' && p.info?.agent?.run === run);
  const paneMatch = !open && fallback?.pane ? panes.get(termKey(fallback.pane)) : null;
  const base = readClosed().find((r) => r.run === run) || (open && closeRecordOf(open[1], open[0])) || null;
  const rec = base?.session ? base
    : fallback?.session ? {
      ...(base || {}),
      kind: 'agent',
      run: fallback.run || run || '',
      session: fallback.session,
      engine: fallback.engine || base?.engine || '',
      ...(fallback.source || base?.source ? { source: fallback.source || base.source } : {}),
      cwd: fallback.cwd || base?.cwd || paneMatch?.info?.cwdNow || paneMatch?.info?.cwd || '',
      context: fallback.context || base?.context || paneMatch?.ctx || '',
      pane: base?.pane || (fallback.pane ? termKey(fallback.pane) : ''),
    } : base;
  if (!rec?.session) { toast('找不到这个 Agent 的原生会话，请从会话历史里续接', 'warn'); return Promise.resolve(false); }
  return reopenClosed(rec);
}

// FT46-01: every member of a batch is created or resumed at once, then all
// tabs are placed in one render: each recorded tab's split tree is rebuilt
// with the terminals that came back (leaves that did not collapse away). A tab
// that is still open (收拾 closed only some of its panes) gets its layout back
// when it holds nothing the recorded tree did not; otherwise the reopened
// panes form a new tab at the recorded position.
async function reopenBatch(g) {
  const focus = focusRef(), ws = focus.wsID;
  if (!ws || reopening) return false;
  reopening = true;
  try {
    const jobs = g.recs.map((rec) => ({ rec, ctx: reopenCtx(rec) }));
    const results = await Promise.all(jobs.map((j) => (j.ctx ? startReopen(j.rec, ws, j.ctx, focus.hostID) : { error: '原目录已不在这个工作区' })));
    if (!stillFocused(focus)) return false;
    const opened = [], failed = [];
    let already = 0;
    jobs.forEach((j, i) => {
      const r = results[i];
      if (r.info) opened.push({ ...j, info: r.info });
      else if (r.running && app.terms.has(r.running)) { forgetClosed(j.rec, ws, focus.hostID); already++; }
      else failed.push(j.rec);
    });
    const tabs = new Map();
    for (const o of opened) {
      if (!adoptReopened(o.info, o.ctx)) continue;
      const id = o.ctx + '\u0000' + (o.rec.tabId || o.rec.id);
      if (!tabs.has(id)) tabs.set(id, { ctx: o.ctx, tabId: o.rec.tabId, slot: o.rec.slot, items: [] });
      tabs.get(id).items.push(o);
    }
    const placed = [];
    // Leftmost first, so each finds the tabs before it already back.
    for (const t of [...tabs.values()].sort((a, b) => (a.slot?.prev.length ?? 1e9) - (b.slot?.prev.length ?? 1e9))) {
      const c = ctxUi(t.ctx);
      const map = new Map(t.items.map((o) => [o.rec.pane, { k: 'terminal', id: o.info.id }]));
      const live = t.tabId ? c.tabs.find((x) => x.id === t.tabId) : null;
      const recorded = new Set(t.slot ? leafKeys(t.slot.tree) : []);
      const merge = live && leafKeys(live.tree).every((k) => recorded.has(k));
      if (merge) for (const n of leaves(live.tree)) map.set(paneKey(n), n);
      const tree = t.slot ? rebuildTree(t.slot.tree, map) : null;
      const first = t.items[0].info.id;
      if (merge) { live.tree = tree; live.focus = termKey(first); placed.push({ ctx: t.ctx, tab: live, term: first }); continue; }
      // No recorded layout (or none of its leaves matched): one tab per terminal.
      const trees = tree ? [tree] : t.items.map((o) => ({ k: 'terminal', id: o.info.id }));
      const free = t.tabId && !c.tabs.some((x) => x.id === t.tabId);
      const at = t.slot ? slotIndex(c.tabs.map((x) => x.id), t.slot.prev) : c.tabs.length;
      trees.forEach((tr, i) => {
        const id = tree ? first : tr.id;
        const tab = { id: free && i === 0 ? t.tabId : 'tab-' + id, tree: tr, focus: termKey(id) };
        c.tabs.splice(at + i, 0, tab);
        placed.push({ ctx: t.ctx, tab, term: id });
      });
    }
    if (placed.length) {
      saveUiNow();
      const owner = document.activeElement;
      for (const ctx of new Set(placed.map((x) => x.ctx))) renderContext(ctx);
      // One restored tab becomes the active one; several come back around the
      // tab the user is on. Another context is switched to (focusTerminal).
      const head = placed[0];
      if (placed.length === 1 || head.ctx !== cur()) ctxUi(head.ctx).active = head.tab.id;
      renderTabs();
      const active = document.activeElement;
      if (head.ctx !== cur() || placed.length === 1) focusTerminal(head.term);
      else if (owner && (!active || active === document.body || active === owner)) {
        // Rebuilding the current split re-parents the focused pane. Give the
        // keyboard back only when that rebuild dropped it, as settleWorkspace does.
        if (owner.isConnected && owner.getClientRects().length) { if (owner !== active) owner.focus({ preventScroll: true }); }
        else focusActive();
      }
      bus.emit('terminals-changed');
    }
    if (opened.some((o) => o.rec.kind !== 'shell')) bus.emit('agents-changed');
    const n = opened.length;
    const bits = [n ? `已重新打开 ${n} 个终端` : '没有重新打开终端'];
    if (already) bits.push(`${already} 个会话已在运行`);
    if (failed.length) bits.push(`${failed.length} 个未能打开（${failed.map((r) => `「${r.title || basename(r.cwd)}」`).join('、')}），仍在「最近关闭」里`);
    if (opened.some((o) => o.rec.race || o.rec.fork)) bits.push('同题比较/分叉成员已作为独立 Agent 恢复');
    toast(bits.join('；'), failed.length ? 'warn' : undefined);
    return n > 0;
  } finally {
    reopening = false;
  }
}

// FT110-02 在此重新打开: a plain shell that ended starts again in its own
// pane (same tab and split, swapPaneTerminal), in the directory it ended in;
// its last output stays above the new prompt. Pressed twice before the
// create returns, it still makes one shell.
const PREV_LINES = 500;
const reopeningHere = new WeakSet();
function canOpenExitedAgentShell(p) {
  const card = p?.agent && p.card();
  const reason = endReason(card)?.key;
  return p?.info?.alive === false && card?.terminal === p.id && Number.isInteger(card.exitCode) && (reason === 'exit' || reason === 'signal' || reason === 'oom');
}
async function openExitedAgentShell(p) {
  if (!canOpenExitedAgentShell(p) || reopeningHere.has(p)) return false;
  if (p.hostID !== activeHostID() || p.ws !== app.wsId) {
    if (typeof isFloating === 'function' && isFloating(p) && p.ws) {
      bus.emit('open-here', { hostID: p.hostID || activeHostID(), ws: p.ws, ctx: p.ctx || null, dir: p.info.cwdNow || p.info.cwd, agent: false });
      return true;
    }
    return false;
  }
  reopeningHere.add(p);
  try { return !!await newTerminal(p.info.cwd, { source: p.id }); }
  finally { reopeningHere.delete(p); }
}
async function reopenHere(p) {
  if (!p || p.agent || p.info?.alive || reopeningHere.has(p)) return false;
  const hostID = p.hostID || activeHostID();
  const ws = p.ws || app.wsId, ctx = p.ctx, key = p.key;
  const focus = { hostID, wsID: ws };
  if (!ws || !stillFocused(focus) || !tabOf(ctx, key)) {
    if (typeof isFloating === 'function' && isFloating(p) && typeof toast === 'function') {
      toast('请先切回这个终端所在的主机和工作区，再在此重新打开', 'warn');
    }
    return false;
  }
  const hostApi = apiFor(hostID);
  reopeningHere.add(p);
  try {
    // Where it ended: its last OSC 7 report, else the last cwdNow the page
    // read while it ran (after the exit ptyd says the start directory), else
    // where it started. Outside this workspace's roots: where it started.
    const inWs = (d) => !!d && !!contextOf(app.ws, d);
    const cwd = [p.oscCwd, p.info?.cwdNow, p.info?.cwd].find(inWs) || defaultRoot(ctx);
    const prev = prevOutputTail(paneOutput(p)?.text || '', PREV_LINES);
    const code = p.info?.exitCode;
    let info;
    try { info = await hostApi.createTerminal({ ws, cwd, context: ctx, cols: p.term?.cols || 80, rows: p.term?.rows || 24 }); }
    catch (e) { if (stillFocused(focus)) toastError('重新打开失败：', e); return false; }
    if (!stillFocused(focus) || panes.get(key) !== p) { if (stillFocused(focus)) adoptTerminal(info); return false; }
    swapPaneTerminal(p, { ...info, oldTerminalFree: true });
    panes.get(termKey(info.id))?.showPrev(prev, code);
    return true;
  } finally {
    reopeningHere.delete(p);
  }
}

function paneOutput(pane) {
  const term = pane?.term;
  if (!term) return null;
  const buffer = term.buffer.active;
  return { ...exportSnapshot(buffer, term.cols), alternate: buffer.type === 'alternate', cut: bufferCut(buffer, term.rows, term.options.scrollback) };
}

async function confirmLargeOutput(out, action) {
  if (out.lines <= MAX_EXPORT_LINES) return true;
  return confirmDialog('输出很长', `共 ${out.lines} 行，确定${action}？`, { ok: action });
}

async function copyAllOutput(pane) {
  const out = paneOutput(pane);
  if (!out?.text) { toast('终端没有可复制的输出'); return false; }
  if (out.lines > MAX_EXPORT_LINES && !(await confirmLargeOutput(out, '复制'))) return false;
  return copyText(out.text, out.alternate ? '已复制当前屏幕（全屏程序只复制当前屏，不含回滚）' : out.cut ? `已复制，${cutNote(out.lines)}` : '已复制全部输出');
}

// Blob + <a download>. Chromium saves it directly; inside the Mac shell the
// navigation becomes a WKDownload, whose existing NSSavePanel channel
// (Loom/BrowserDownloads.swift) asks for the destination.
export function downloadText(name, text) {
  const url = URL.createObjectURL(new Blob([text], { type: 'text/plain;charset=utf-8' }));
  const a = h('a', { href: url, download: name, rel: 'noopener' });
  a.style.display = 'none';
  // native-overlay-exempt: empty download link, clicked and removed synchronously.
  document.body.append(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 30000);
  return true;
}

async function saveAllOutput(pane) {
  const out = paneOutput(pane);
  if (!out?.text) { toast('终端没有可保存的输出'); return false; }
  if (!(await confirmLargeOutput(out, '保存'))) return false;
  const name = exportFilename(pane.label());
  downloadText(name, out.cut ? withCutNote(out.text, out.lines) : out.text); // FT60-06
  toast(`已保存 ${name}${out.alternate ? '（当前屏幕）' : out.cut ? `，${cutNote(out.lines)}` : ''}`);
  return true;
}

// The menu's 「粘贴」 reads the clipboard itself (the browser may ask once);
// images still need ⌘V, which carries the file.
async function pasteFromMenu(pane) {
  let text;
  try { text = await navigator.clipboard.readText(); } catch (e) { toastError(`无法读取剪贴板（`, e, { kind: 'warn', suffix: '），请用 ⌘V 粘贴' }); return; }
  if (!text) { toast('剪贴板里没有文本', 'warn'); return; }
  pane.focus();
  if (!pane.pasteText(text)) pane.pasteRaw(text);
}
// Feature modules add items after 「复制选中内容」 (quote.js: 「引用给 Agent」);
// each fn(pane, selection) returns a menu item or null.
export const terminalMenuExtras = [];
function openTerminalMenu(pane, x, y) {
  const selection = pane.term?.hasSelection() ? pane.term.getSelection() : '';
  const tidy = selection ? pane.tidySelection() : null; // FT69-02
  contextMenu(x, y, [
    selection && { label: '复制选中内容', icon: 'copy', onClick: () => copyText(tidy ?? selection) },
    tidy !== null && { label: '复制原样', icon: 'copy', title: '保留 TUI 的缩进、⏺ / ⎿ 标记和行尾空格', onClick: () => copyText(selection) },
    selection && { label: '作为 JSON 查看', icon: 'code', onClick: () => import('./data-viewer.js').then((m) => m.viewJSON(selection, { copy: copyText })).catch((e) => toastError('打开 JSON 查看器失败：', e)) },
    ...terminalMenuExtras.map((fn) => fn(pane, selection)),
    pane.info.alive && navigator.clipboard?.readText && { label: '粘贴', icon: 'paste', onClick: () => pasteFromMenu(pane) },
    { label: '复制全部输出', icon: 'copy', onClick: () => copyAllOutput(pane) },
    { label: '保存输出为文件…', icon: 'file', onClick: () => saveAllOutput(pane) },
    // FT160-01
    broadcastMember(pane) !== null && { label: broadcastMember(pane) ? '本窗格不参与广播' : '本窗格重新参与广播', icon: 'send', onClick: () => setBroadcastMember(pane, !broadcastMember(pane)) },
    answerable(pane.card()) && { label: '查看回答里的表格', icon: 'layout', title: '把 Agent 最近一条回答里的 Markdown 表格按原文显示，可复制为 TSV', onClick: () => openAnswer(answerSource(pane), { tables: true }) },
    '-',
    { label: isFloating(pane) ? '放回原位置' : '放入浮动终端', icon: 'terminal', onClick: () => isFloating(pane) ? floating.close() : floating.open(pane) },
    !isFloating(pane) && { label: '向右拆分', icon: 'splitH', onClick: () => split(pane.key, 'h') },
    !isFloating(pane) && { label: '向下拆分', icon: 'splitV', onClick: () => split(pane.key, 'v') },
    !isFloating(pane) && splitRemoteItem(pane),
    !isFloating(pane) && unsplitItems(activeTab(), pane.key)[0],
    !isFloating(pane) && zoomItem(pane.key),
    { label: '复制当前目录', icon: 'copy', onClick: () => copyText(pane.info.cwdNow || pane.info.cwd, '已复制当前目录') },
    '-',
    isFloating(pane) ? { label: '关闭浮层并放回终端', icon: 'restore', onClick: () => floating.close() } : { label: '关闭终端', icon: 'x', danger: true, onClick: () => closePane(pane.key) },
  ].filter(Boolean), { label: '终端操作' });
}

// ---------- frame ----------
// Observe the one visible header, never the transcript or inactive tabs.
// A status notice needs the whole row back, even between tab renders.
function sessionTitleLayout(tabbar) {
  let pane, view;
  const join = tabbar.querySelector('.tile-join');
  const notice = ':scope > :is(.pane-agent-state,.pane-tag,.pane-remote,.pane-link-state,.pane-interrupted,.pane-git-op,.pane-perm):not([hidden])';
  const paint = () => {
    const merge = pane && !view.hidden && view.classList.contains('single') && join.hidden
      && pane.el.classList.contains('chat-active') && !pane.head.querySelector(notice);
    tabbar.classList.toggle('solo-chat', !!merge);
  };
  const observer = new MutationObserver(paint);
  return (tabs) => {
    const tree = tabs?.length === 1 && tabs[0].tree;
    const next = tree?.k === 'terminal' ? panes.get(paneKey(tree)) : null;
    const parent = next?.el.closest('.term-tabview');
    if (pane === next && view === parent) return;
    observer.disconnect();
    view = parent;
    pane = view ? next : null;
    if (pane) {
      observer.observe(view, { attributeFilter: ['hidden', 'class'] });
      observer.observe(join, { attributeFilter: ['hidden'] });
      observer.observe(pane.el, { attributeFilter: ['class'] });
      observer.observe(pane.head, { attributeFilter: ['hidden'], subtree: true });
    }
    paint();
  };
}

export function initTerminals(area) {
  root = area;
  let mode = app.settings.workspaceMode, enterMode = app.settings.workingEnterMode;
  bus.on('settings', (settings) => {
    const changed = mode !== settings.workspaceMode;
    if (!changed && enterMode === settings.workingEnterMode) return;
    mode = settings.workspaceMode;
    enterMode = settings.workingEnterMode;
    for (const pane of new Set([...pool.panes.values(), ...viewPanes()])) {
      const chat = pane.chat;
      if (!chat || chat.toggle.hidden) continue;
      if (changed) {
        chat.clearPreference();
        const active = mode === 'session';
        if (chat.active !== active) {
          const hadFocus = pane.el.isConnected && pane.el.contains(document.activeElement);
          chat.setActive(active, false);
          if (hadFocus) (active ? chat.focus() : pane.focus());
        } else {
          pane.placeChatDetails(active ? chat : null);
        }
      }
      if (chat.active) chat.updateDeliveryControls(chat.currentCard());
    }
    if (changed && cur() && workspaceState === 'ready' && !T().tabs.length) renderEmpty(cur());
  });
  bus.on('profiles', () => {
    if (mode === 'terminal' && cur() && workspaceState === 'ready' && !T().tabs.length) renderEmpty(cur());
  });
  tabsEl = h('div.tabs', { role: 'tablist', 'aria-label': '终端标签' });
  let fadeFrame = 0;
  tabsEl.addEventListener('scroll', () => {
    if (fadeFrame) return;
    fadeFrame = requestAnimationFrame(() => { fadeFrame = 0; fadeTabs(); });
  }, { passive: true });
  // ST-05: an ordinary mouse wheel scrolls the strip sideways (its scrollbar
  // is hidden); a trackpad's own horizontal swipe is left alone.
  tabsEl.addEventListener('wheel', (e) => {
    if (!e.deltaY || Math.abs(e.deltaX) > Math.abs(e.deltaY) || tabsEl.scrollWidth <= tabsEl.clientWidth) return;
    e.preventDefault();
    tabsEl.scrollLeft += e.deltaMode === 1 ? e.deltaY * 16 : e.deltaY;
  }, { passive: false });
  // Any width change (window, sidebar or editor drag, a new tab) keeps the
  // current tab in view. Next frame, not inside the callback: fadeTabs shows
  // or hides the 「更多标签」 button, which resizes the strip again (WebKit
  // reports that as a ResizeObserver loop error).
  let stripFrame = 0;
  new ResizeObserver(() => {
    if (stripFrame) return;
    stripFrame = requestAnimationFrame(() => { stripFrame = 0; scrollIntoStrip(tabsEl, tabsEl.querySelector('[aria-selected="true"]')); fadeTabs(); });
  }).observe(tabsEl);
  tabsEl.addEventListener('pointerleave', () => tabsEl.style.removeProperty('--tab-w'));
  addBtn = h('button.tab-new', { type: 'button', title: `新建终端、浏览器或 Agent (${shortcutOf('newTerminal')})；按住 ${isMac ? 'Option' : 'Alt'} 点击可选任意根目录`, 'aria-label': '新建终端、浏览器或 Agent', 'aria-haspopup': 'menu', 'aria-expanded': 'false',
    onclick: (e) => openAddMenu(e.currentTarget, { any: e.altKey }) }, icon('plus'));
  moreBtn = h('button.tab-more', { type: 'button', hidden: true, title: '更多标签', 'aria-label': '更多标签', 'aria-haspopup': 'menu', onclick: (e) => { if (tabSearchOpen()) closeTabSearch(true); else openMoreTabs(e.currentTarget); } }, icon('chevronDown'));
  const reader = h('button.reader-open', { type: 'button', 'aria-pressed': 'false',
    oncontextmenu: e => {
      e.preventDefault();
      const p = panes.get(reader.dataset.reader);
      if (p) tabMenu(e.clientX, e.clientY, tabOf(p.ctx, p.key), p);
    },
    onclick: () => {
      const p = panes.get(reader.dataset.reader);
      if (!p) return;
      const t = T();
      if (reader.getAttribute('aria-pressed') === 'true' && t.tabs.some(tab => tab.id === p.returnTab)) {
        activate(p.returnTab); focusActive();
      } else revealPane(p.key, { focus: true });
    } }, icon('code'), '代码');
  tabsEl.reader = h('div.reader-entry', { hidden: true }, reader, h('button.reader-close', {
    type: 'button', title: '关闭代码区及所有文件', 'aria-label': '关闭代码区及所有文件',
    onclick: () => closePane(reader.dataset.reader),
  }, icon('x')));
  const showSidebar = h('button.icon-btn.show-sidebar', {
    type: 'button', title: '打开侧栏', 'aria-label': '打开侧栏', 'aria-controls': 'sidebar',
    onclick: () => bus.emit('run', 'focusSidebar'),
  }, icon('sidebarLeft'));
  const tabbar = h('div.tabbar', showSidebar, tabsEl, moreBtn, addBtn, tileJoinButton(), h('div.fill'), tabsEl.reader,
    h('div.tools',
      h('button.icon-btn.workspace-tools', { type: 'button', title: '工作区工具与窗格布局', 'aria-label': '工作区工具与窗格布局', 'aria-haspopup': 'menu', onclick: (e) => {
        const anchor = e.currentTarget;
        const r = anchor.getBoundingClientRect();
        const tools = app.settings.workspaceMode === 'session' ? [
          { label: '新建浏览器窗格', icon: 'link', key: shortcutOf('newBrowser'), onClick: () => bus.emit('run', 'newBrowser') },
          { label: '新建终端或 Agent…', icon: 'plus', key: shortcutOf('newTerminal'), onClick: () => openAddMenu(anchor) },
          '-',
        ] : [];
        contextMenu(r.left, r.bottom, [
          { label: '工作区文件', icon: 'listTree', key: shortcutOf('workspaceFiles'), onClick: () => bus.emit('run', 'workspaceFiles') },
          ...tools,
          { label: '向右拆分', icon: 'splitH', key: shortcutOf('splitTerminal'), onClick: () => splitFocused('h') },
          { label: '向下拆分', icon: 'splitV', key: shortcutOf('splitTerminalDown'), onClick: () => splitFocused('v') },
          { label: '均分窗格', icon: 'layout', onClick: () => { const tab = T()?.tabs.find((t) => t.id === T().active); if (tab) equalizeTab(tab); } },
          zoomItem(layoutFocus()),
          ...(activeTab() ? [...unsplitItems(activeTab(), layoutFocus()), '-', { label: '关闭窗格', icon: 'x', key: shortcutOf('closeTab'), danger: true, onClick: () => closeFocused() }] : []),
        ], { anchor, label: '工作区工具与窗格布局' });
      } }, icon('layout'))));
  tabsEl.addEventListener('keydown', (e) => {
    const tabs = (T()?.tabs || []).filter(t => t.tree.k !== 'file');
    const i = tabs.findIndex(t => t.id === e.target.closest('.tab')?.dataset.tab);
    // ⌘⇧←/→ (Ctrl+Shift elsewhere): the keyboard way to move a tab (ST-07).
    if ((e.key === 'ArrowRight' || e.key === 'ArrowLeft') && e.shiftKey && (isMac ? e.metaKey : e.ctrlKey) && i >= 0) {
      e.preventDefault();
      const tab = tabs[i];
      const target = tabs[i + (e.key === 'ArrowRight' ? 1 : -1)];
      if (target) reorderTab(tab, T().tabs.indexOf(target));
      tabsEl.querySelector(`[data-tab="${CSS.escape(tab.id)}"]`)?.focus();
      return;
    }
    if (e.key === 'ArrowRight' || e.key === 'ArrowLeft') {
      e.preventDefault();
      const n = tabs[(i + (e.key === 'ArrowRight' ? 1 : -1) + tabs.length) % tabs.length];
      if (n) {
        activate(n.id);
        // N-8: arrow-key tab switching does not emit terminal-focus, so the
        // shell would keep suppressing the previous run's notifications.
        window.__loomPublishVisible?.();
        tabsEl.querySelector(`[data-tab="${CSS.escape(n.id)}"]`)?.focus();
      }
    } else if ((e.key === 'Home' || e.key === 'End') && tabs.length && e.target.classList.contains('tab')) {
      // ST-15: first / last tab, like every other tablist.
      e.preventDefault();
      const n = tabs[e.key === 'Home' ? 0 : tabs.length - 1];
      activate(n.id);
      window.__loomPublishVisible?.();
      tabsEl.querySelector(`[data-tab="${CSS.escape(n.id)}"]`)?.focus();
    } else if (e.key === 'Enter' || e.key === ' ') { if (e.target.classList.contains('tab')) { e.preventDefault(); focusActive(); } }
    else if (e.key === 'Delete') {
      // A strip drag can leave the keyboard on a tab it did not activate.
      const t = tabs.find((tab) => tab.id === e.target.closest('.tab')?.dataset.tab);
      if (t) { e.preventDefault(); closeTab(t.id); }
    }
    // A-02: the tab menu and rename without a mouse (the sidebar's ContextMenu / ⇧F10, F2).
    else if (e.key === 'ContextMenu' || (e.key === 'F10' && e.shiftKey) || e.key === 'F2') {
      const el = e.target.closest('.tab');
      const tab = el && tabs.find((t) => t.id === el.dataset.tab);
      const p = tabLabelPane(tab);
      if (!p) return;
      e.preventDefault();
      if (e.key === 'F2') { rename(p); return; }
      const r = el.getBoundingClientRect();
      tabMenu(r.left, r.bottom, tab, p);
    }
  });
  bodyEl = h('div.term-body');
  root.append(tabbar, bodyEl);
  syncSessionTitle = sessionTitleLayout(tabbar);
  floating = new FloatingTerminal({
    save: (state) => { app.ui.floatingTerminal = sanitizeFloatingTerminal(state); saveUiNow(); },
    pin: (p, on) => on ? pool.pin(poolKey(p.id, p.hostID)) : pool.unpin(poolKey(p.id, p.hostID)),
    visibilityChanged: () => bus.emit('floating-terminal', floating?.state ? { hostID: floating.state.hostID, ws: floating.state.ws, id: floating.state.id, collapsed: !!floating.state.collapsed } : null),
    // 窗格被搬进浮层后原 tabview 里只剩占位：若它正是当前放大窗格则先退出放大，再重算小 × 显隐。
    layoutChanged: () => {
      const p = floating?.pane;
      if (p && p.hostID === activeHostID() && p.ws === app.wsId) {
        const ctx = p.ctx || termCtx.get(p.id);
        const tab = ctx && tabOf(ctx, p.key);
        const el = tab && spaces.get(ctx)?.tabEls.get(tab.id);
        if (tab && (zoomed.get(tab.id)?.key === p.key || el?.dataset.zoom === p.key)) {
          setZoom(ctx, tab, null);
        }
        if (tab && typeof broadcasts !== 'undefined' && broadcasts.has(tab.id) && !reconcileBroadcast(tab)) {
          applyBroadcast(tab);
          renderTabs();
          bus.emit('broadcast-changed');
          bus.emit('terminals-changed');
        }
      }
      syncPaneCloseButtons();
    },
    search: (p) => p && (p.chat?.active ? (p.chat.navigation.open('search'), true) : openTerminalSearch(p)),
    focus: () => { if (!focusActive()) addBtn?.focus(); },
    dragEnded: () => resizeGate.dragEnded(),
    returnPane: (p, state, focus) => {
      if (p.hostID !== activeHostID() || p.ws !== app.wsId) { p._observedOnce = false; return; }
      termCtx.set(p.id, state.ctx);
      if (spaces.has(state.ctx)) renderContext(state.ctx);
      const tab = tabOf(state.ctx, p.key);
      if (tab && typeof broadcasts !== 'undefined' && broadcasts.has(tab.id)) {
        applyBroadcast(tab);
        renderTabs();
        bus.emit('broadcast-changed');
        bus.emit('terminals-changed');
      }
      if (focus && visiblePane(p.key)) p.focus();
      syncTermBodyRail(bodyEl);
    },
    resolve: async (state) => {
      const info = await apiFor(state.hostID).terminal(state.id);
      if (info.ws !== state.ws) throw new Error('终端已移动到其它工作区，请从原标签重新浮动');
      let pane = pool.get(poolKey(state.id, state.hostID));
      if (!pane) {
        pane = new TerminalPane({ ...info, hostID: state.hostID });
        pool.add(poolKey(state.id, state.hostID), pane);
      }
      return pane;
    },
  });
  registerFloatingTerminalCommands(floating, focusedPane);
  bus.on('workspace', carryFloatingLayout);
  // An ssh session can drop without a keypress or server event. Manual CLIs
  // use the sidebar's shared observation below so every view gets one state.
  // On-demand visible poller: zero idle timers when no live non-agent SSH pane exists.
  let remotePollerPrimed = false;
  const hasRemotePane = () => {
    for (const p of panes.values()) {
      if (p.kind === 'terminal' && p.info?.alive && !p.agent && p.info.remote) return true;
    }
    return false;
  };
  const remotePoller = createVisiblePoller({
    isVisible: () => !document.hidden && hasRemotePane(),
    load: () => {
      if (!remotePollerPrimed) { remotePollerPrimed = true; return hasRemotePane(); }
      let found = false;
      for (const p of panes.values()) {
        if (p.kind === 'terminal' && p.info?.alive && !p.agent && p.info.remote) {
          found = true;
          p.refreshCwd();
        }
      }
      return found;
    },
    onData: (found) => (found ? 3000 : null),
    onError: () => (hasRemotePane() ? 3000 : null),
  });
  syncRemotePoller = () => {
    if (hasRemotePane()) {
      if (!remotePoller.live) { remotePollerPrimed = false; remotePoller.start(); }
    } else if (remotePoller.live) {
      remotePoller.stop();
      remotePollerPrimed = false;
    }
  };
  bindPageVisibility(remotePoller);
  syncRemotePoller();
  bus.on('agent-terminals', (list, hostID) => {
    if (!hostFocused(hostID)) return;
    const batch = { runs: [], dirtyTabs: false, dirtyBroadcastTabs: undefined, dirtyDedupeTabs: null, changed: false, startedAt: list?._startedAt };
    for (const t of list) {
      const p = floating?.pane?.hostID === hostID && floating.pane.id === t.id ? floating.pane : t.ws === app.wsId ? panes.get(termKey(t.id)) : null;
      // Managed panes normally use run events. A released Agent or managed
      // lifecycle transition (alive / awaitingViewer / exitCode) must still
      // update the pane even when its IO socket was evicted.
      const managedLifecycleChanged = !!(p?.agent && t.agent && (
        t.agent.run !== p.agent.run ||
        t.alive !== p.info.alive ||
        !!t.awaitingViewer !== !!p.info.awaitingViewer ||
        (t.exitCode ?? null) !== (p.info.exitCode ?? null)
      ));
      if (p?.kind === 'terminal' && (!p.agent || !t.agent || managedLifecycleChanged)) p.observeTerminal(t, batch);
    }
    for (const run of batch.runs) run();
    if (batch.dirtyDedupeTabs) for (const tab of batch.dirtyDedupeTabs) dedupeHeads(tab);
    if (batch.dirtyTabs) renderTabs();
    if (batch.dirtyBroadcastTabs) {
      for (const tab of batch.dirtyBroadcastTabs) {
        applyBroadcast(tab);
        reconcileBroadcast(tab);
      }
    }
    if (batch.changed) bus.emit('terminals-changed', { terminalListChanged: false });
  });
  bus.on('agent-interrupted', (run, hostID = activeHostID()) => {
    const fp = floating?.pane;
    if (fp && fp.agent?.run === run && sameHostID(fp.hostID, hostID) && fp.stopChip) fp.updateAgentInfo();
  });
  blockMenu = installCommandBlocks({
    register, isMac,
    focused: visibleFocusedPane,
    focusRef,
    targets: (p) => (p.released || (p.hostID && p.hostID !== activeHostID()) || (p.ws && p.ws !== app.wsId) ? [] : contextTerminals(p.ctx)),
    // delivery.js pulls in the Agent views; loaded on first use.
    deliver: (o) => {
      const focus = focusRef();
      const hostID = o.hostID || focus.hostID;
      return import('./delivery.js').then((m) => (
        !stillFocused(focus) || activeHostID() !== hostID
          ? { ok: false, notSent: true, error: '已取消' }
          : m.deliver({ ...o, hostID, valid: () => stillFocused(focus) })
      ));
    },
    focusTerminal, toast, contextMenu,
    copy: copyText,
    // FT60-06: 「保存这条命令的输出…」 through the same download as the pane's.
    save: (title, text) => { const name = exportFilename(title); downloadText(name, text); return name; },
    rerun: (pane, command) => (blockRerun ? blockRerun(pane, command) : false),
    handoff: {
      on: (pane) => !!blockHandoff?.on(pane),
      cached: (pane) => blockHandoff?.cached(pane) || null,
      load: (pane) => blockHandoff.load(pane),
      set: (pane, seq, on) => blockHandoff.set(pane, seq, on),
    },
  });
  const centerOccludedByView = () => typeof document !== 'undefined' && (
    !!document.getElementById?.('main')?.classList?.contains?.('settings-active')
    || !!(document.getElementById?.('overview') && !document.getElementById('overview').hidden)
  );
  bus.on('workspace-deleted', ({ hostID, wsID } = {}) => {
    if (floating?.state && wsID && sameHostID(floating.state.hostID, hostID || activeHostID()) && floating.state.ws === wsID) {
      floating.close({ focus: false });
    }
  });
  bus.on('settings-visibility', (open) => { if (open && !floating?.hasFocus()) closeTerminalSearch(); });
  bus.on('overview-visibility', (open) => { if (open && !floating?.hasFocus()) closeTerminalSearch(); });
  installTermSearch({
    register, isMac, focusedPane, paneOf, revealPane, toast,
    openTerminalSearch,
    isActivePane: (pane) => {
      if (isFloating(pane)) return floating.hasFocus();
      if (typeof document !== 'undefined' && (
        !!document.getElementById?.('main')?.classList?.contains?.('settings-active')
        || !!(document.getElementById?.('overview') && !document.getElementById('overview').hidden)
      )) return false;
      const tab = activeTab();
      return pane.ctx === cur() && !!tab && panes.get(tab.focus || leafKeys(tab.tree)[0]) === pane;
    },
  });
  installTermHints({ register, focusedPane, toast });
  // FT19-01 平铺显示 / 均分窗格: layout-only edits of the current context's tabs.
  installTile({
    register, shortcutOf, paneKey, leafKeys, stopBroadcast, paneChips,
    tabs: () => (workspaceState === 'ready' && cur() ? T() : null),
    tabsOf: (ctx) => (workspaceState === 'ready' && app.ui.contexts[ctx]) || null,
    cur: () => cur(),
    want: (ctx) => bus.emit('want-context', ctx),
    wsId: () => app.wsId,
    pane: (k) => panes.get(k),
    commit: (active) => {
      const c = T();
      c.active = active;
      for (const t of c.tabs) reconcileBroadcast(t);
      saveUiNow();
      renderContext(cur());
      if (active) activate(active);
      focusActive();
      bus.emit('terminals-changed');
    },
  });
  // v1.37: broadcast input to the tab's other plain shells. The shortcut is
  // a toggle; the two palette entries name the two directions explicitly.
  // K-05: with a browser pane focused the key opens the inspector instead (browser.js browserInspect).
  register('broadcastInput', {
    title: '广播输入到本标签的所有终端', icon: 'send', category: '终端', key: 'Mod+Alt+I',
    enabled: () => { if (centerOccludedByView()) return false; if (getCommand('browserInspect')?.enabled?.()) return true; const tab = activeTab(); return !!tab?.tree && (broadcasting(tab) || broadcastPanesOf(tab).length >= 2); },
    run: () => runCommand('browserInspect') || toggleBroadcast(),
  });
  // FT60-02: back to the newest output from anywhere in the scrollback.
  // ⌘End as in Terminal.app and iTerm2 (Ctrl+End elsewhere; in a terminal
  // the Ctrl+Alt alias, plain Ctrl+End stays the shell's).
  register('scrollTerminalBottom', {
    title: '滚到最底部', icon: 'chevronDown', category: '终端', key: 'Mod+End',
    enabled: () => { const p = visibleFocusedPane(); return p?.kind === 'terminal' && !!p.term; },
    run: () => { const p = visibleFocusedPane(); if (p?.kind !== 'terminal' || !p.term) return false; p.scrollToBottom(); return true; },
  });
  // FT160-01: one pane out of (or back into) the tab's broadcast.
  register('excludeBroadcastPane', {
    title: '本窗格不参与广播', icon: 'send', category: '终端',
    enabled: () => broadcastMember(focusedPane()) === true,
    run: () => setBroadcastMember(focusedPane(), false),
  });
  register('includeBroadcastPane', {
    title: '本窗格重新参与广播', icon: 'send', category: '终端',
    enabled: () => broadcastMember(focusedPane()) === false,
    run: () => setBroadcastMember(focusedPane(), true),
  });
  register('stopBroadcast', {
    title: '停止广播', icon: 'send', category: '终端',
    enabled: () => broadcasting(),
    run: () => stopBroadcast(),
  });
  // A-02: the tab menu's rename and reset, reachable from the palette.
  register('renameTerminal', {
    title: '重命名终端', icon: 'edit', category: '终端', // F2 on a focused tab
    enabled: () => focusedPane()?.kind === 'terminal',
    run: () => rename(focusedPane()),
  });
  register('showAgentPlan', {
    title: '查看 Agent 的计划', icon: 'task', category: 'Agent',
    enabled: () => !!agentPlan(focusedPane()),
    run: () => showPlanOf(focusedPane()),
  });
  register('resetAgentState', {
    title: '重置 Agent 状态', icon: 'refresh', category: 'Agent',
    enabled: () => !!focusedPane()?.agent,
    run: () => { const p = focusedPane(); if (!p?.agent) return false; bus.emit('agent-reset', { run: p.agent.run, hostID: p.hostID, wsID: p.ws }); return true; },
  });
  // Keyboard entry point for the Agent conversation rail. The terminal owns
  // Tab, so the command palette (Ctrl+Shift+P) is the reliable way to reach
  // the rail without stealing any terminal key.
  register('focusAgentRail', {
    title: '聚焦 Agent 终端滚动定位', icon: 'agents', category: 'Agent',
    enabled: () => {
      const p = focusedPane();
      const rail = p?.chat?.active ? p.chat.rail : p?.rail;
      return !!rail && rail.el?.dataset?.state === 'available' && (rail.shown?.length || 0) > 0;
    },
    run: () => {
      const p = focusedPane();
      const rail = p?.chat?.active ? p.chat.rail : p?.rail;
      if (!rail || rail.el?.dataset?.state !== 'available' || !(rail.shown?.length > 0)) return false;
      rail.el.focus();
      return true;
    },
  });
  // v1.41. On non-Mac the second spec (Ctrl+Alt+Shift+T) is the displayed one,
  // so ⌘⇧T and Ctrl+Alt+Shift+T both reopen without conflicting with Ctrl+Shift+T.
  registerAgentNotifyCommands(() => {
    const p = focusedPane();
    return p?.agent?.run ? { run: p.agent.run, hostID: p.hostID, ws: p.ws } : null;
  });
  // FT130-01: the Agent on screen, renamed in its tab like a terminal.
  const renameAgentTarget = () => (floating?.hasFocus() && floating.pane?.agent ? floating.pane : (!centerOccludedByView() ? tabLabelPane(activeTab()) : null));
  register('renameAgent', {
    title: '重命名当前 Agent', icon: 'edit', category: 'Agent',
    enabled: () => !!renameAgentTarget()?.agent,
    run: () => rename(renameAgentTarget()),
  });
  register('reopenClosedTerminal', {
    title: '重新打开关闭的终端', icon: 'restore', category: '终端',
    key: ['Mod+Shift+T', 'Mod+Ctrl+Shift+T'],
    enabled: () => !!app.wsId && !centerOccludedByView(),
    run: () => reopenHandlers.some((fn) => fn()) || reopenLastClosed(),
  });
  register('recentlyClosed', {
    title: '最近关闭的终端…', icon: 'clock', category: '终端',
    enabled: () => !!app.wsId,
    run: () => openRecentlyClosed(),
  });
  register('tidyContext', {
    title: '收拾这个上下文…', icon: 'check', category: '终端',
    enabled: () => !!cur(),
    run: () => openTidy(),
  });
  register('viewAgentAnswer', {
    title: '查看 Agent 本轮回答', icon: 'eye', category: 'Agent',
    // A browser or phone pane has no card: nothing to show.
    enabled: () => answerable(focusedPane()?.card?.()),
    run: () => openAnswer(answerSource(focusedPane())),
  });
  register('copyAgentAnswer', {
    title: '复制 Agent 最后的回答（Markdown）', icon: 'copy', category: 'Agent',
    enabled: () => answerable(focusedPane()?.card?.()),
    run: () => copyAnswer(answerSource(focusedPane())),
  });
  register('copyTerminalOutput', {
    title: '复制全部输出', icon: 'copy', category: '终端',
    enabled: () => !!focusedPane()?.term,
    run: () => copyAllOutput(focusedPane()),
  });
  register('saveTerminalOutput', {
    title: '保存输出为文件…', icon: 'file', category: '终端',
    enabled: () => !!focusedPane()?.term,
    run: () => saveAllOutput(focusedPane()),
  });
}
// A pointer closing tabs in a shrunk strip: the rest keep this width until
// the pointer leaves the strip, so the next tab's × lands where this one was.
function holdTabWidth() {
  const w = tabsEl.querySelector('.tab')?.getBoundingClientRect().width;
  if (w) tabsEl.style.setProperty('--tab-w', w + 'px');
}
function fadeTabs() {
  if (!tabsEl) return;
  const { scrollLeft, clientWidth, scrollWidth } = tabsEl;
  tabsEl.classList.toggle('fade-start', scrollLeft > 2);
  tabsEl.classList.toggle('fade-end', scrollLeft + clientWidth < scrollWidth - 2);
  if (moreBtn) {
    const hideMore = scrollWidth <= clientWidth + 2;
    if (moreBtn.hidden !== hideMore) moreBtn.hidden = hideMore;
  }
}
// FT67-02: terminal id → the sidebar's suffix for same-titled Agents of this
// workspace, so a tab reads exactly like its sidebar row.
export function workspaceTags() {
  const wsId = app.wsId;
  const agents = app.agentsByWs.get(wsId) || [];
  const d = new Date();
  let key = `${wsId || ''}\0${d.getFullYear()}-${d.getMonth()}-${d.getDate()}`;
  for (let i = 0; i < agents.length; i++) {
    const a = agents[i];
    if (!a || !a.terminal) continue;
    key += `\x1eA\x1f${a.terminal}\x1f${a.title || ''}\x1f${a.profile || ''}\x1f${a.engine || ''}\x1f${a.context || ''}\x1f${a.created || ''}`;
  }
  for (const x of app.terms.values()) {
    if (!x || !x.alive || (x.ws || wsId) !== wsId) continue;
    if (x.agent?.run) {
      const a = x.agent;
      key += `\x1eM\x1f${x.id}\x1f${a.run}\x1f${a.title || ''}\x1f${a.profile || ''}\x1f${a.engine || ''}\x1f${x.context || ''}\x1f${a.created || ''}`;
    } else if (x.unmanaged?.engine) {
      const u = x.unmanaged;
      key += `\x1eU\x1f${x.id}\x1f${u.engine}\x1f${u.name || ''}\x1f${u.title || ''}\x1f${x.title || ''}\x1f${x.pinned ? 1 : 0}\x1f${x.context || ''}\x1f${x.created || ''}`;
    }
  }
  const hit = workspaceTags._c;
  if (hit && hit.key === key) return hit.tags;
  const terms = [...app.terms.values()].map((x) => (x.ws ? x : { ...x, ws: wsId }));
  const tags = agentNameTags(wsId, agentRows(wsId, agents, terms), { cli: cliLabel, clock: startClock });
  workspaceTags._c = { key, tags };
  return tags;
}
// An open terminal's name as its tab and sidebar row read it (title, plus the
// FT67-02 suffix for a same-titled Agent); '' when it is not open here.
export function terminalName(termId) {
  const p = panes.get(termKey(termId));
  if (!p) return '';
  const tag = workspaceTags().get(p.id);
  return tag ? `${p.label()} · ${tag}` : p.label();
}
// The strip hides its scrollbar, so an overflowing strip gets a list of every
// tab with a query input. The list is rebuilt from live state on every refresh
// (tabsearch.js subscribes to the same lifecycle events as renderTabs), so a
// closed or renamed tab never leaves a stale row.
function openMoreTabs(anchor) {
  const t = T();
  if (!t) return;
  // ST-12: each entry says its state (dot, waiting/error words, 未读) in the
  // strip's own order; Delete or Backspace on a focused row closes its tab.
  // workspaceTags() walks every terminal and builds the Agent name table for
  // the whole workspace: compute it once per row build, not once per tab
  // (hundreds of tabs otherwise paid the full O(N) table N times per keystroke).
  const buildRows = () => {
    const tags = workspaceTags();
    const cur = T();
    return (cur?.tabs || []).map((tab) => {
      if (tab.tree?.k === 'file') return null;
      const s = tabState(tab);
      if (!s) return null;
      const tag = s.p.kind === 'terminal' ? tags.get(s.p.id) || '' : '';
      const words = [(s.st === 'waiting' || s.st === 'error') ? s.stText : '', s.unread ? '未读' : ''].filter(Boolean).join(' · ');
      return {
        id: tab.id,
        title: s.p.label(),
        type: s.p.kind === 'terminal' ? (s.p.isAgentPane ? 'agent' : 'shell') : '',
        tag,
        words,
        active: tab.id === cur?.active,
        logo: s.st ? statusEl(s.st, { sm: true }) : s.p.logo(),
        onActivate: () => { activate(tab.id); focusActive(); },
        // The same close path and confirmation as the strip's × button; the
        // resulting terminals-changed event repaints the open list.
        onDelete: () => closeTab(tab.id),
      };
    }).filter(Boolean);
  };
  openTabSearch(anchor, buildRows);
}

// What a tab shows about its panes: the pane it is named after, the status of
// the pane that needs most attention, that status in words, and unread.
// renderTabs and the 「更多标签」 list (ST-12) read the same answer.
function tabState(tab) {
  const keys = leafKeys(tab.tree);
  const p = panes.get(tab.focus) || panes.get(keys[0]);
  if (!p) return null;
  const ps = [];
  const unknown = linkUnknown(p.hostID);
  let top = null, topAtt = -2, topSt = null, firstSt = null, unread = false;
  for (let i = 0; i < keys.length; i++) {
    const x = panes.get(keys[i]);
    if (!x) continue;
    ps.push(x);
    const a = x.attention?.() ?? -1;
    const xu = x.unread?.();
    const xs = unknown ? null : x.status();
    const shown = xs === 'done' && xu ? 'unread-done' : xs;
    if (a > topAtt) { topAtt = a; top = x; topSt = shown; }
    if (!firstSt && shown) firstSt = shown;
    if (!unread && xu) unread = true;
  }
  const st = unknown ? 'unknown' : topSt || firstSt || null;
  const stText = top?.agent && st === (unknown ? top.status() : topSt)
    ? (typeof agentDisplayText === 'function' ? agentDisplayText(top.card()) : stateLabel(top.card()))
    : statusText(st);
  return { keys, p, ps, st, stText, unread };
}
function renderTabs() {
  if (!tabsEl) return;
  paintTileJoin();
  // Agent state refreshes rebuild the strip; keep the pressed tab alive until
  // its click has been dispatched.
  if (deferRender(renderTabs)) return;
  count('render.tabs');
  const t = T();
  syncSessionTitle(t?.tabs);
  // Files have a stable control outside the horizontally scrolling session list.
  const readerTab = t?.tabs.find(tab => tab.tree?.k === 'file');
  const readerActive = readerTab && readerTab.id === t.active;
  if (tabsEl.reader) {
    const group = readerTab && panes.get(paneKey(readerTab.tree));
    tabsEl.reader.hidden = !group;
    if (group) {
      group.returnTab = readerTab.tree.returnTab;
      const button = tabsEl.reader.firstElementChild;
      button.dataset.reader = group.key;
      button.setAttribute('aria-pressed', String(readerActive));
      button.title = readerActive && group.returnTab ? '返回上个会话' : group.following ? '查看最近的改动' : group.current;
      button.setAttribute('aria-label', group.label());
      button.classList.toggle('dirty', group.dirty);
    }
  }
  if (renaming && panes.get(renaming.key || termKey(renaming.id)) !== renaming.pane) {
    renaming = null;
  }
  if (renaming) renaming.rendering = true; // removing the input must not count as a user blur
  // A full re-render replaces the focused input; remember its selection so the
  // draft keeps its caret instead of jumping to the end.
  const focused = document.activeElement?.classList.contains('tab-rename')
    ? { id: document.activeElement.dataset.renameId, start: document.activeElement.selectionStart, end: document.activeElement.selectionEnd }
    : null;
  // A live render replaces every tab node. Keep the keyboard on the same tab
  // by its data-tab, not on the node that just went away.
  const focusedTab = document.activeElement?.closest?.('.tab')?.dataset.tab || null;
  // Native HTML5 drops need the target element to survive a live Agent update.
  const dropTarget = tabsEl.querySelector('.tab.drop-before, .tab.drop-after');
  // A rename input must survive too: replacing it ends the native IME candidate
  // window and loses the guard's WebKit compositionend → redispatched Enter carry.
  const currentRename = tabsEl.querySelector('.tab-rename');
  const renameTarget = renaming && panes.get(renaming.key) === renaming.pane && currentRename?.dataset.renameId === renaming.id ? currentRename.closest('.tab') : null;
  const liveTabs = new Map(); // existing tab → fresh contents, morphed after all rows are built
  let restore = null;
  if (!t) { tabsEl.textContent = ''; tabsSignature = ''; if (renaming) renaming.rendering = false; if (typeof clearRenameLatest === 'function') clearRenameLatest(); else syncRenameLatest?.(); return; }
  const prevByTab = new Map();
  for (const child of tabsEl.children || []) {
    const id = child.dataset?.tab;
    if (id) prevByTab.set(id, child);
  }
  // Built aside, then patched in: a tab that looks the same keeps its element.
  const next = [];
  const sig = [t.active];
  const tags = workspaceTags();
  // A forEach callback closes over prevByTab. Its nested event handlers then
  // retain every earlier strip through that map, even after the tabs detach.
  for (const [i, tab] of t.tabs.entries()) {
    if (tab === readerTab) continue;
    // one attention order for sidebar, tabs and badge (v1.10)
    const state = tabState(tab);
    if (!state) continue;
    const { keys, p, ps, st, stText } = state;
    const agentPane = ps.find((x) => x.agent);
    const agentCard = agentPane ? app.agents.get(agentPane.agent.run) : null;
    const agentLeader = agentCard?.leader === true;
    const lead = p.kind === 'terminal' ? leadBadge(p.card()) : null;
    const sel = tab.id === t.active && !(pendingNewTab?.selected && pendingNewTab.ctx === cur());
    const bcast = broadcasts.has(tab.id);
    const isUnread = state.unread;
    // EX1-06: a plain shell's long command; an Agent's own news keeps its color.
    const news = ps.some((x) => x.agent && x.unread?.()) ? null : ps.some((x) => x.cmdNews === 'fail') ? 'fail' : ps.some((x) => x.cmdNews) ? 'ok' : null;
    // A pane without a header cannot show its own link marker; the tab shows
    // it, so a lone plain shell still says its link is down (OR-021).
    let link = null;
    for (let j = 0; j < ps.length; j++) {
      const x = ps[j];
      if (x.kind !== 'terminal' || !x.linkCurrent || !x.el.classList.contains('headless')) continue;
      if (x.linkCurrent.kind === 'exhausted') { link = x.linkCurrent; break; }
      if (!link) link = x.linkCurrent;
    }
    const ren = canRename(p) && renaming?.pane === p ? renaming : null;
    const rawLabel = p.label();
    const tag = p.kind === 'terminal' ? tags.get(p.id) || '' : '';
    const label = tag ? `${rawLabel} · ${tag}` : rawLabel;
    const rm = p.remote?.() || null; // the focused pane's: where typing goes
    const cwd = p.info?.cwdNow || p.info?.cwd || '';
    const creatorTitle = p.kind === 'terminal' ? terminalCreatorLines(p.info) : [];
    const digit = digitForTab(i, t.tabs.length);
    const shortcut = digit ? shortcutOf('focusTab' + digit) : '';
    const agPlan = agentCard?.plan;
    const validPlan = agPlan && Array.isArray(agPlan.items) && Number.isInteger(agPlan.total) && agPlan.total >= 1 && Number.isInteger(agPlan.done);
    const planStep = validPlan && agPlan.done < agPlan.total ? (agPlan.items.find((it) => it.status === 'in_progress')?.text || '') : '';
    const planKey = validPlan ? `${agPlan.done}/${agPlan.total}\x1f${planStep}` : '';
    const cp = agentCard?.continue?.plan;
    const continueKey = cp ? (cp.status === 'stopped' ? `s:${cp.reason || ''}` : cp.sent > 0 ? `n:${cp.sent}/${cp.limit}` : (cp.status === 'needs-you' || cp.status === 'failed' || cp.status === 'queued') ? `${cp.status}:${cp.reason || ''}` : '') : '';
    const launchView = p.kind === 'launch' ? p.view?.() : null;
    const logoKey = p.kind === 'terminal'
      ? (p.agent ? `ag:${p.agent.profile || ''}` : 'term')
        : p.kind === 'launch'
          ? `ln:${launchView?.command || p.leaf?.command || launchView?.profile || ''}:${launchView?.engine || p.leaf?.engine || ''}`
          : p.kind === 'session'
            ? `sv:${p.engine || ''}`
            : p.kind;
    const tabKey = [
      tab.id, tab.focus || '', p.key, sel ? 1 : 0, bcast ? 1 : 0, isUnread ? (news || 1) : 0,
      st || '', stText || '', agentPane?.agent?.run || '', agentLeader ? 1 : 0,
      logoKey, lead ? `${lead.count ?? '?'}\x1f${lead.title}` : '', planKey, continueKey,
      rawLabel, tag,
      rm ? `${rm.short}\x1f${rm.title}\x1f${rm.aria}` : '',
      link ? `${link.kind}\x1f${link.short}\x1f${link.title || ''}` : '',
      keys.length, cwd, creatorTitle.length ? creatorTitle.join('\n') : '', shortcut,
    ].join('\x1e');
    const live = dropTarget?.dataset.tab === tab.id ? dropTarget : renameTarget?.dataset.tab === tab.id ? renameTarget : null;
    const existing = !ren && !live ? prevByTab.get(tab.id) : null;
    if (existing && existing._tabKey === tabKey && existing._tabRef === tab && existing._paneRef === p && existing._treeRef === tab.tree
      && existing.getAttribute?.('aria-selected') === (sel ? 'true' : 'false')
      && !existing.classList?.contains('drop-before') && !existing.classList?.contains('drop-after') && !existing.classList?.contains('rename-error')) {
      sig.push([label, rm?.short || '', st || '', link?.short || '', isUnread ? news || 1 : 0, bcast ? 1 : 0, keys.length].join(':'));
      next.push(existing);
      continue;
    }
    if (ren && (ren.focusPending || (focused && focused.id === p.id))) restore = { id: p.id, select: ren.focusPending, start: focused?.start, end: focused?.end };
    const stCls = st ? (typeof stClass === 'function' ? stClass(st) : st) : '';
    const tabStop = sel || readerActive && !next.length;
    const tabClasses = [isUnread ? 'unread' + (news ? ' cmd-' + news : '') : '', lead ? 'has-lead' : ''].filter(Boolean).join(' ');
    const el = h('div.tab' + (ren?.error ? '.rename-error' : ''), {
      role: 'tab', tabindex: tabStop ? '0' : '-1', 'aria-selected': sel ? 'true' : 'false',
      dataset: stCls ? { tab: tab.id, agentSt: stCls } : { tab: tab.id },
      class: tabClasses || undefined,
      'aria-label': `${label}${lead ? '，' + lead.title : ''}${rm ? '，' + rm.aria : ''}${st ? '，' + stText : ''}${link ? '，' + link.short : ''}${isUnread ? (news === 'fail' ? '，命令失败未查看' : news ? '，命令完成未查看' : '，未读') : ''}${bcast ? '，广播中' : ''}${keys.length > 1 ? `，${keys.length} 个窗格` : ''}${ren ? '，正在重命名' : ''}`,
      title: `${label}${lead ? '\n' + lead.title : ''}\n${cwd}${creatorTitle.length ? `\n${creatorTitle.join('\n')}` : ''}${shortcut ? `\n${shortcut}` : ''}`,
      onpointerdown: (e) => startTabDrag(e, e.currentTarget, tab),
      onclick: (e) => {
        if (e.target.closest('button, .tab-rename') || tabDragEnded()) return;
        // Clicking an inactive tab re-renders the strip, so the second click of
        // a double-click lands on a fresh element; detail === 2 still reaches us.
        if (e.detail >= 2 && canRename(p)) { rename(p); return; }
        activate(tab.id);
        focusActive();
      },
      onauxclick: (e) => { if (e.button === 1) { e.preventDefault(); holdTabWidth(); closeTab(tab.id); } },
      ondblclick: (e) => { if (!e.target.closest('button, .tab-rename') && !tabDragEnded() && canRename(p)) rename(p); },
      oncontextmenu: (e) => { e.preventDefault(); tabMenu(e.clientX, e.clientY, tab, p); },
    },
      bcast ? h('span.bcast-badge', { title: '广播输入已开启：输入会发送到本标签的其它终端' }, '广播') : null,
      st && agentPane ? h('button.st-btn', { type: 'button', tabindex: '-1',
        title: `${stText}：查看 Agent 会话信息`, 'aria-label': `查看 Agent 会话信息（${stText}）`,
        onclick: (e) => { e.stopPropagation(); bus.emit('open-agent', agentPane.agent.run); } }, statusEl(st)) : st ? statusEl(st) : null,
      st ? null : p.logo(),
      lead ? h('span.agent-lead', { title: lead.title, 'aria-hidden': 'true' },
        h('span.agent-lead-label', 'Lead'), h('span.agent-lead-count', lead.count ?? '?')) : null,
      agentPane ? planChip(agPlan, 'tab:' + agentPane.agent.run, () => app.agents.get(agentPane.agent.run)?.plan) : null,
      agentPane ? continueChip(agentCard?.continue) : null,
      ren ? tabRenameInput(ren, p) : tag ? h('span.label.tagged', h('span.label-title', rawLabel), h('span.label-tag', '· ' + tag)) : h('span.label', rawLabel),
      rm && !ren ? h('span.tab-remote', { title: rm.title, 'aria-hidden': 'true' }, rm.short) : null,
      link ? tabLinkState(link) : null,
      keys.length > 1 ? h('span.n', { 'aria-hidden': 'true' }, `×${keys.length}`) : null,
      isUnread && !st ? icon('bell', 'bell') : null,
      h('button.close', { type: 'button', tabindex: '-1', 'aria-label': '关闭标签', title: '关闭标签', onclick: (e) => { e.stopPropagation(); holdTabWidth(); closeTab(tab.id); } }, icon('x')));
    if (ren) ren.focusPending = false;
    // Everything that can move a tab in the strip. Only a change here needs
    // scrollIntoStrip/fadeTabs, whose offsetLeft/scrollWidth reads force a
    // layout; an output storm that changes no tab must not force one.
    sig.push([label, rm?.short || '', st || '', link?.short || '', isUnread ? news || 1 : 0, bcast ? 1 : 0, keys.length].join(':'));
    // What the tab's handlers captured beyond what it shows: its pane, tree and run.
    let node = el;
    if (dropTarget?.dataset.tab === tab.id) {
      el.classList.add(dropTarget.classList.contains('drop-before') ? 'drop-before' : 'drop-after');
    }
    if (live) {
      // Update the existing tab through the same morph handler/DOM channel used
      // for drop targets. Its input and direct composition listeners stay put;
      // only changed attributes, handlers and non-field children are patched.
      liveTabs.set(live, el);
      node = live;
    }
    stamp(node, tab.id, tab.focus, p.key, tab.tree, agentPane?.agent?.run ?? null);
    if (ren || live) {
      node._tabKey = '';
    } else {
      node._tabKey = tabKey;
      node._tabRef = tab;
      node._paneRef = p;
      node._treeRef = tab.tree;
    }
    next.push(node);
  }
  for (const pending of pendingNewTabs.values()) {
    if (pending.ctx !== cur()) continue;
    if (pending.draft) {
      next.push(h('div.tab.session-draft', { role: 'tab', tabindex: '0', 'aria-selected': 'true',
        dataset: { tab: pending.id }, title: pending.cwd, onclick: () => pending.input.focus(),
        onauxclick: e => { if (e.button === 1) { e.preventDefault(); pending.close(); } } },
        h('span.label', '新会话'),
        h('button.close', { type: 'button', 'aria-label': '关闭新会话', title: '关闭新会话 (Esc)',
          onclick: e => { e.stopPropagation(); pending.close(); } }, icon('x'))));
      sig.push(pending.id);
      continue;
    }
    next.push(h('div.tab', { role: 'tab', tabindex: '0', 'aria-selected': pending.selected ? 'true' : 'false',
      dataset: { tab: pending.id }, 'aria-label': '正在新建终端',
      onclick: () => { pendingNewTab?.drop?.(); if (pendingNewTab) pendingNewTab.selected = false; pendingNewTab = pending; pending.selected = true; renderContext(pending.ctx); pending.input.focus(); } },
      icon('terminal'), h('span.label', basename(pending.cwd))));
    sig.push([pending.id, pending.selected ? 1 : 0].join(':'));
  }
  if (liveTabs.size) {
    const children = [];
    for (const old of tabsEl.childNodes) children.push(liveTabs.get(old) || old);
    morph(tabsEl, children);
  }
  patchChildren(tabsEl, next);
  if (restore) {
    const input = tabsEl.querySelector(`.tab-rename[data-rename-id="${CSS.escape(restore.id)}"]`);
    // morph kept the composing input focused; focusing it or rewriting its
    // selection here would itself disturb the native candidate window.
    if (input && document.activeElement !== input) {
      input.focus({ preventScroll: true });
      if (restore.select) input.select();
      else if (restore.start !== null && restore.start !== undefined) { try { input.setSelectionRange(restore.start, restore.end); } catch { /* number input? no */ } }
    }
  } else if (focusedTab && !terminalFocusPending()) {
    tabsEl.querySelector(`.tab[data-tab="${CSS.escape(focusedTab)}"]`)?.focus({ preventScroll: true });
  }
  if (renaming) renaming.rendering = false;
  const nextSig = sig.join('|');
  if (nextSig !== tabsSignature) {
    tabsSignature = nextSig;
    if (typeof requestAnimationFrame === 'function') {
      if (!tabsEl._stripLayoutFrame) {
        tabsEl._stripLayoutFrame = requestAnimationFrame(() => {
          if (tabsEl) tabsEl._stripLayoutFrame = 0;
          if (!tabsEl) return;
          scrollIntoStrip(tabsEl, tabsEl.querySelector('[aria-selected="true"]'));
          fadeTabs();
        });
      }
    } else {
      scrollIntoStrip(tabsEl, tabsEl.querySelector('[aria-selected="true"]'));
      fadeTabs();
    }
  }
  syncRenameLatest();
}

// FT67-03: a reused session that moved on to another task keeps its first
// title. While an Agent's tab is being renamed, 「用最近一条指令」 under the
// box (or ↓ in it) fills in the title loomd derives from the newest
// instruction by the first prompt's rule; Enter still confirms. It is never
// applied on its own. The strip clips its overflow, so the button floats.
let renameLatestEl = null;
function clearRenameLatest() {
  renameLatestEl?.remove();
  renameLatestEl = null;
}
function renameLatestTitle(ren) {
  const p = ren && panes.get(termKey(ren.id));
  const latest = p?.agent ? app.agents.get(p.agent.run)?.latestTitle || '' : '';
  return latest && latest !== ren.original ? latest : '';
}
function syncRenameLatest() {
  const latest = renaming && !renaming.saving ? renameLatestTitle(renaming) : '';
  const input = latest ? tabsEl.querySelector(`.tab-rename[data-rename-id="${CSS.escape(renaming.id)}"]`) : null;
  if (!input) { clearRenameLatest(); return; }
  if (!renameLatestEl) {
    renameLatestEl = h('button.tab-rename-latest', { 'data-native-overlay': true,
      type: 'button', tabindex: '-1', id: 'tab-rename-latest',
      // The rename box keeps focus: a blur would save the draft.
      onpointerdown: (e) => e.preventDefault(), onmousedown: (e) => e.preventDefault(),
      onclick: () => useRenameLatest(),
    }, '用最近一条指令', h('span.k', { 'aria-hidden': 'true' }, '↓'));
    document.body.append(renameLatestEl);
  }
  renameLatestEl.title = latest;
  renameLatestEl.setAttribute('aria-label', `用最近一条指令：${latest}（↓）`);
  input.setAttribute('aria-describedby', 'tab-rename-latest');
  const r = input.getBoundingClientRect();
  Object.assign(renameLatestEl.style, { left: `${Math.round(r.left)}px`, top: `${Math.round(r.bottom + 4)}px` });
}
function useRenameLatest() {
  const latest = renaming && !renaming.saving ? renameLatestTitle(renaming) : '';
  const input = latest ? tabsEl.querySelector(`.tab-rename[data-rename-id="${CSS.escape(renaming.id)}"]`) : null;
  if (!input) return false;
  renaming.value = latest;
  renaming.error = null;
  input.value = latest;
  input.removeAttribute('aria-invalid');
  input.closest('.tab')?.classList.remove('rename-error');
  input.focus({ preventScroll: true });
  input.setSelectionRange(latest.length, latest.length);
  return true;
}

// ---------- tab / sidebar drag, unsplit, dock (D70, ST-07, FT31-03) ----------
function reorderTab(tab, index) {
  const c = T();
  const next = c && moveTo(c.tabs, tab.id, index);
  if (!next) return false;
  c.tabs.splice(0, c.tabs.length, ...next);
  saveUiNow();
  renderTabs();
  return true;
}
export function placePaneTabBefore(key, beforeId, ctx = cur()) {
  // The tab may have opened in another context (a drop on that context's
  // strip); look it up where it actually is instead of assuming cur().
  const target = ctx || cur(), c = ctxUi(target), tab = tabOf(target, key);
  if (!c || !tab) return false;
  const rest = c.tabs.filter((t) => t !== tab);
  const at = beforeId ? rest.findIndex((t) => t.id === beforeId) : -1;
  return reorderTab(tab, at < 0 ? rest.length : at);
}
const {
  tabDragEnded, startTabDrag, showTabDrop,
  sessionDropTarget, showSessionDrop, dropTab,
  rowDragEnded, startRowDrag, freshTabId, newPaneTab,
  noteDetachedBrowsers, applyTabs, restoreBorrowedBrowser,
  canUnsplit, unsplitPane, unsplitAllIn, layoutFocus,
  unsplitFocused, unsplitAllFocused, dockTabInto, dockItems, unsplitItems,
} = createDragController({
  getTabsEl: () => tabsEl,
  cur, T, activeTab, tabPanes,
  tabOf: (ctx, key) => tabOf(ctx, key),
  panes, paneKey, termKey, leafKeys,
  focusedPane: () => focusedPane(),
  reorderTab,
  renderContext: (ctx) => renderContext(ctx),
  activate: (id) => activate(id),
  focusActive: () => focusActive(),
  stopBroadcast, reconcileBroadcast, applyBroadcast,
});
export {
  sessionDropTarget, showSessionDrop, rowDragEnded, startRowDrag,
  restoreBorrowedBrowser, canUnsplit, unsplitPane, unsplitAllIn,
  unsplitFocused, unsplitAllFocused,
};

// The tab's copy of a header-less pane's link marker: same short text, colour
// and hover sentence; exhausted reconnects through the status bar's entry.
function tabLinkState(n) {
  const attrs = { dataset: { kind: n.kind }, title: n.title, 'aria-label': n.title };
  if (n.kind !== 'exhausted') return h('span.pane-link-state.tab-link-state', { ...attrs, role: 'status' }, n.short);
  return h('button.pane-link-state.tab-link-state.clickable', { ...attrs, type: 'button', tabindex: '-1',
    onclick: (e) => { e.stopPropagation(); manualReconnect(); } }, n.short);
}

function space(ctx) {
  let s = spaces.get(ctx);
  if (!s) { s = { el: h('div.ctx-space', { dataset: { ctx }, hidden: ctx !== cur() }), tabEls: new Map(), order: [] }; spaces.set(ctx, s); bodyEl.append(s.el); } // a tab added in the background (loomd ui terminal new) stays out of sight
  return s;
}
// ---------- pane zoom (temporary maximize) ----------
// tab id → zoom state (pane-zoom-model.js). Only classes on the tab's existing
// DOM change: the saved tree, the pane elements and their terminals stay as
// they are, so a zoom costs one ResizeObserver refit of the zoomed pane and
// none for the hidden ones (a hidden host measures 0 and refit skips it).
const zoomed = new Map();
function zoomKey(tab) {
  const saved = tab && zoomed.get(tab.id);
  if (!saved) return null;
  const z = liveZoom(saved, leafKeys(tab.tree));
  if (!z || isFloating(panes.get(z.key))) { zoomed.delete(tab.id); return null; }
  return z.key;
}
// The split children on the path from the tab to the zoomed pane stay; their
// siblings and the dividers between them are hidden by app.css (.zoomed).
function applyZoom(ctx, tab, el) {
  const key = zoomKey(tab);
  const target = key && panes.get(key)?.el;
  el.classList.remove('zoomed');
  delete el.dataset.zoom;
  el.querySelectorAll('.zoom-on').forEach((n) => n.classList.remove('zoom-on'));
  if (!target || !el.contains(target)) { if (key) zoomed.delete(tab.id); return; }
  for (let n = target; n && n !== el; n = n.parentElement) if (n.classList.contains('split-child')) n.classList.add('zoom-on');
  el.classList.add('zoomed');
  el.dataset.zoom = key;
}
export const zoomedPane = (tab = activeTab()) => (tab && cur() ? zoomKey(tab) : null);
// Apply a zoom change to the tab on screen without rebuilding it. The keyboard
// stays in the zoomed pane; when it was elsewhere (a menu, the bar) it goes to
// the pane that is zoomed or was just restored. `handoffKey` names a pane that
// is taking over the keyboard while a zoom is restored (onFocus → exitPaneZoom):
// without it the restore would yank focus back to the formerly zoomed pane.
function setZoom(ctx, tab, next, handoffKey = null) {
  const el = space(ctx).tabEls.get(tab.id);
  if (!el) return false;
  const before = zoomKey(tab) || el.dataset.zoom || null;
  if (next) zoomed.set(tab.id, next); else zoomed.delete(tab.id);
  applyZoom(ctx, tab, el);
  renderTabHeaders(el, tab, ctx);
  const handoff = !next && handoffKey && handoffKey !== before && panes.has(handoffKey) ? handoffKey : null;
  const key = handoff || next?.key || before;
  if (next && tab.focus !== key) { tab.focus = key; saveUiNow(); }
  const p = panes.get(key);
  // Only xterm's own focus: PaneTerminal.focus() also refits, and the
  // ResizeObserver already does that once; a second refit in the next frame
  // would send the same resize twice.
  const isOccluded = typeof centerOccluded === 'function' ? centerOccluded() : (typeof document !== 'undefined' && (
    !!document.getElementById?.('main')?.classList?.contains?.('settings-active')
    || !!(document.getElementById?.('overview') && !document.getElementById('overview').hidden)
  ));
  if (p && !isFloating(p) && !isOccluded && p.ctx === cur() && !el.hidden && !p.el.contains(document.activeElement)) { if (p.term) { p.term.focus(); onFocus(key); } else p.focus?.(); }
  if (!next && before && ctx === cur() && !el.hidden) {
    if (typeof panes !== 'undefined' && typeof leafKeys === 'function' && tab?.tree) {
      for (const k of leafKeys(tab.tree)) {
        if (k === before) continue;
        const p = panes.get(k);
        if (p && (typeof isFloating !== 'function' || !isFloating(p))) {
          if (p._updateDirty) { p._updateDirty = false; p.update?.(); }
          if (p.chat && !p.chat.disposed) p.chat.onReveal?.();
        }
      }
    }
    bgPump();
    requestAnimationFrame(() => {
      if (el.hidden || zoomKey(tab)) return;
      const ps = leafKeys(tab.tree).filter((k) => k !== before).map((k) => panes.get(k)).filter((s) => s && !isFloating(s));
      for (const s of ps) s.ensureOpen?.({ refit: false });
      // A restored sibling also gets a ResizeObserver delivery. Share its
      // next frame instead of claiming the same PTY size twice.
      for (const s of ps) s.refit?.();
    });
  }
  bus.emit('pane-zoom', { tab: tab.id, key: zoomKey(tab) });
  return true;
}
export function togglePaneZoom(key) {
  const ctx = cur(), tab = activeTab();
  if (!tab || !ctx) return false;
  if (floating?.hasFocus()) { toast('先将浮动终端放回原位置，再放大窗格'); return false; }
  const leaves = leafKeys(tab?.tree);
  const at = key || focusedPane()?.key || tab.focus;
  const target = leaves.includes(at) ? at : tab.focus && leaves.includes(tab.focus) ? tab.focus : leaves[0];
  if (leaves.length < 2 && !zoomKey(tab)) { toast(ZOOM_NOT_SPLIT); return false; }
  return setZoom(ctx, tab, toggledZoom(zoomed.get(tab.id), target, leaves));
}
export function exitPaneZoom(tab = activeTab(), handoffKey = null) {
  const ctx = cur();
  const el = tab && ctx && spaces.get(ctx)?.tabEls.get(tab.id);
  if (!tab || !ctx || (!zoomKey(tab) && !el?.classList.contains('zoomed'))) return false;
  return setZoom(ctx, tab, null, handoffKey);
}
export const canZoomPane = () => { const tab = activeTab(); return !!tab && !!cur() && (leafKeys(tab?.tree).length > 1 || !!zoomKey(tab)); };
// The menu row for 「放大 / 还原窗格」 on pane `key` of the tab on screen.
const zoomItem = (key) => {
  const on = !!zoomedPane(), ok = canZoomPane();
  return { label: paneZoomTitle(on), icon: on ? 'restore' : 'maximize', key: shortcutOf('zoomPane'), disabled: !ok, title: ok ? paneZoomHint(on) : ZOOM_NOT_SPLIT, onClick: () => togglePaneZoom(key) };
};
// Double-click on a pane header (pane-zoom-model.js ZOOM_HEADS). Buttons,
// chips and fields in the header keep their own meaning.
function zoomFromHead(e, ctx, el) {
  const head = e.target.closest?.(ZOOM_HEADS);
  if (!head || e.target.closest(HEAD_SKIP) || !el.contains(head)) return;
  const key = head.closest('.pane')?.dataset.pane;
  const tab = el._tab;
  if (!key || !tab || ctx !== cur() || tab.id !== ctxUi(ctx).active || !leafKeys(tab?.tree).includes(key)) return;
  if (leafKeys(tab?.tree).length < 2 && !zoomKey(tab)) return;
  e.preventDefault();
  window.getSelection?.()?.removeAllRanges();
  setZoom(ctx, tab, toggledZoom(zoomed.get(tab.id), key, leafKeys(tab?.tree)));
}
// A bar above a zoomed tab: says which pane is zoomed and restores it. It is a
// tab header, not part of any pane head, so pane heads keep their own buttons.
const zoomBars = new Map();
tabHeaders.push((tab, ctx) => {
  const key = zoomKey(tab);
  if (!key) return [];
  const p = panes.get(key);
  let bar = zoomBars.get(tab.id);
  if (!bar) {
    const name = h('span.zoom-name');
    const btn = h('button.btn.sm.zoom-restore', { type: 'button', title: paneZoomHint(true), 'aria-label': paneZoomTitle(true), onclick: () => exitPaneZoom() }, icon('restore'), '还原');
    bar = { name, el: h('div.zoom-bar', { role: 'status', dataset: { zoomBar: '' } }, icon('maximize'), h('span.zoom-text', '已放大'), name, btn) };
    zoomBars.set(tab.id, bar);
  }
  bar.name.textContent = p?.label?.() || '';
  return [bar.el];
});
// A tab closed or the workspace left: nothing to hold on to.
bus.on('terminals-changed', () => {
  const ids = new Set();
  for (const s of spaces.values()) for (const el of s.tabEls.values()) if (el._tab) ids.add(el._tab.id);
  for (const id of [...zoomed.keys()]) if (!ids.has(id)) zoomed.delete(id);
  for (const id of [...zoomBars.keys()]) if (!ids.has(id)) zoomBars.delete(id);
});
// Esc restores where it has no other owner (pane-zoom-model.js ESC_OWNERS): in
// a terminal's screen it belongs to the program, so there ⌘⇧↩, the bar or a
// double-click on the header restore.
window.addEventListener('keydown', (e) => {
  if (e.key !== 'Escape' || e.defaultPrevented || !zoomed.size || centerOccluded() || dialogOpen() || menuOpen() || isImeOwned(e) || floating?.hasFocus?.()) return;
  const tab = activeTab();
  const zoomedKey = tab && cur() ? zoomKey(tab) : null;
  if (!escRestoresZoom({ key: e.key, zoomed: zoomedKey, defaultPrevented: e.defaultPrevented, inside: !!e.target?.closest?.(ESC_OWNERS) })) return;
  e.preventDefault();
  exitPaneZoom(tab);
});

// A request starts at this page's tab/context reveal handler, not at a remote
// API call or a native input event. Only terminal leaves of this tab are named.
function noteTabSwitch(tab, phase, reuse = false) {
  if (document.visibilityState !== 'visible') return;
  for (const key of leafKeys(tab?.tree)) {
    if (!key.startsWith('terminal:')) continue;
    const scope = { hostID: activeHostID(), ws: app.wsId, id: key.slice('terminal:'.length) };
    if (phase === 'request') { if (!reuse || !switchTimings.pending(scope)) switchTimings.begin(scope); }
    else switchTimings.mark(switchTimings.pending(scope), 'revealMs');
  }
}

function renderTab(ctx, tab, syncCloseButtons = true) {
  const s = space(ctx);
  let el = s.tabEls.get(tab.id);
  const wasHidden = !el || el.hidden;
  const hidden = tab.id !== ctxUi(ctx).active || !!(pendingNewTab?.selected && pendingNewTab.ctx === ctx);
  const revealing = ctx === cur() && !hidden;
  if (revealing && wasHidden) noteTabSwitch(tab, 'request', true);
  if (!el) {
    el = h('div.term-tabview', { role: 'tabpanel' });
    el.hidden = hidden;
    el.addEventListener('dblclick', (e) => zoomFromHead(e, ctx, el));
    s.tabEls.set(tab.id, el);
    s.el.append(el);
  }
  // Keep an unchanged tree mounted, including its split containers. Check
  // live pane instances and release generations, not just their saved IDs.
  // Ratio-only updates (e.g. equalizeTab) sync flex styles in place without
  // detaching live TerminalPane / BrowserPane DOM trees.
  const wasZoomed = !!el.classList?.contains?.('zoomed');
  const prevZoomKey = el.dataset?.zoom || null;
  const mounted = el.parentNode === s.el && el._treeRoot?.parentNode === el
    && (mountedNode(tab, tab.tree, el._treeRoot) || syncMountedSplit(tab, tab.tree, el._treeRoot));
  const scrollState = [];
  const chatScrollState = [];
  if (mounted) for (const key of leafKeys(tab.tree)) panes.get(key).el.classList.toggle('focused', tab.focus === key);
  else {
    for (const key of tab.tree ? leafKeys(tab.tree) : []) {
      const p = panes.get(key);
      if (p?.term && !p.released) {
        const buf = p.term.buffer?.active;
        scrollState.push([p, { atBottom: !buf || buf.viewportY >= buf.baseY, viewportY: buf?.viewportY ?? 0 }]);
      }
      if (p?.chat && !p.chat.disposed) {
        const savedChat = p.chat.captureScrollState?.();
        if (savedChat) chatScrollState.push([p, savedChat]);
      }
    }
    el.textContent = '';
    el._treeRoot = tab.tree ? buildNode(tab, tab.tree) : null;
    if (el._treeRoot) el.append(el._treeRoot);
  }
  el.classList.toggle('single', !!tab.tree?.k);
  el._tab = tab;
  applyZoom(ctx, tab, el);
  const unzoomed = wasZoomed && !el.classList?.contains?.('zoomed');
  if (el.hidden !== hidden) el.hidden = hidden;
  if (!mounted) {
    for (const [p, saved] of scrollState) {
      if (p.released || !p.term) continue;
      const vp = p.term._core?._viewport;
      if (vp) { vp._latestYDisp = undefined; vp.queueSync?.(); }
      if (saved.atBottom) p.term.scrollToBottom?.();
      else p.term.scrollToLine?.(saved.viewportY);
    }
    for (const [p, saved] of chatScrollState) {
      if (!p.chat || p.chat.disposed) continue;
      p.chat.restoreScrollState?.(saved);
    }
  }
  renderTabHeaders(el, tab, ctx);
  if (!el.hidden && ctx === cur() && typeof panes !== 'undefined' && typeof leafKeys === 'function' && tab?.tree) {
    const zk = typeof zoomKey === 'function' ? zoomKey(tab) : null;
    for (const k of leafKeys(tab.tree)) {
      if (zk && k !== zk) continue;
      const p = panes.get(k);
      if (p?._updateDirty && (typeof isFloating !== 'function' || !isFloating(p))) {
        p._updateDirty = false;
        p.update?.({ dedupe: false });
      }
    }
  }
  dedupeHeads(tab);
  applyBroadcast(tab);
  if (syncCloseButtons) syncPaneCloseButtons([el]);
  if (!el.hidden) {
    if ((wasHidden || (mounted && unzoomed && !s.el.hidden)) && ctx === cur() && typeof panes !== 'undefined' && typeof leafKeys === 'function' && tab?.tree) {
      for (const k of leafKeys(tab.tree)) {
        if (!wasHidden && k === prevZoomKey) continue;
        const p = panes.get(k);
        if (p?.chat && !p.chat.disposed && (typeof isFloating !== 'function' || !isFloating(p))) p.chat.onReveal?.();
      }
    }
    if (ctx === cur()) noteTabSwitch(tab, 'reveal');
    if (ctx === cur()) bgPump(); // connects what is shown now, not on the next frame
    refitRevealedTab(ctx, tab, el);
  }
}

// Frame IDs belong to a mounted view. Putting one on a saved tab makes
// the restore observer treat the next paint as a user layout change.
function refitRevealedTab(ctx, tab, el) {
  if (el._revealRaf !== undefined) cancelAnimationFrame(el._revealRaf);
  el._revealRaf = requestAnimationFrame(() => {
    delete el._revealRaf;
    if (ctx !== cur() || el.hidden || ctxUi(ctx).active !== tab.id || space(ctx)?.tabEls.get(tab.id) !== el) return;
    const visible = leafKeys(tab.tree).map((key) => panes.get(key)).filter(Boolean);
    for (const p of visible) p.ensureOpen?.({ refit: false });
    for (const p of visible) p.refit?.(true);
  });
}

function mountedNode(tab, n, node) {
  if (!n || !node) return false;
  if (n.k) {
    const p = panes.get(paneKey(n)), mount = node._paneMount;
    return p && p.el === node && mount?.pane === p && mount.generation === p.mountGeneration
      && !p.released && !isFloating(p)
      && !(pendingSplits.get(p.key) || []).some(pending => pending.tab === tab);
  }
  const mount = node._splitMount, children = node.children;
  return mount?.node === n && mount.d === n.d && mount.r === n.r && children.length === 3
    && children[0] === mount.a && children[1] === mount.sash && children[2] === mount.b
    && children[0].children.length === 1 && children[2].children.length === 1
    && mountedNode(tab, n.a, children[0].children[0]) && mountedNode(tab, n.b, children[2].children[0]);
}
function syncMountedSplit(tab, n, node) {
  const sameShape = (cur, el) => {
    if (!cur || !el) return false;
    if (cur.k) return mountedNode(tab, cur, el);
    const mount = el._splitMount, children = el.children;
    return !!(mount && mount.d === cur.d && children.length === 3
      && children[0] === mount.a && children[1] === mount.sash && children[2] === mount.b
      && children[0].children.length === 1 && children[2].children.length === 1
      && sameShape(cur.a, children[0].children[0]) && sameShape(cur.b, children[2].children[0]));
  };
  if (!sameShape(n, node)) return false;
  const apply = (cur, el) => {
    if (!cur || cur.k || !el) return;
    const mount = el._splitMount;
    mount.node = cur;
    if (mount.r !== cur.r) {
      mount.r = cur.r;
      mount.a.style.flex = `${cur.r} 1 0`;
      mount.b.style.flex = `${1 - cur.r} 1 0`;
      mount.sash.setAttribute?.('aria-valuenow', Math.round(cur.r * 100));
    }
    apply(cur.a, mount.a.children[0]);
    apply(cur.b, mount.b.children[0]);
  };
  apply(n, node);
  return true;
}
// 「3 分钟前」 on the check chips ages once a minute while any is shown; the
// timer stops when none is.
const checkPanes = new Set();
let checkTimer = 0;
function tickCheckChips() {
  if (checkTimer || !checkPanes.size) return;
  checkTimer = setInterval(() => {
    for (const p of checkPanes) if (p.released) checkPanes.delete(p);
    if (!checkPanes.size) { clearInterval(checkTimer); checkTimer = 0; return; }
    if (document.hidden) return;
    for (const p of checkPanes) p.renderCheck(p.checkLast);
  }, 60_000);
}
// Split panes keep one compact header line without repeating what the tab or the
// pane above already shows: the program name when it equals the tab title, the
// directory when it equals the previous pane's. A header left with no
// information at all is hidden (panehead-model.js); only the pane's 1px focus
// line remains, and the terminal search bar moves to the pane's top edge.
function dedupeHeads(tab) {
  const keys = leafKeys(tab.tree);
  const ps = keys.map((k) => panes.get(k)).filter((x) => x?.kind === 'terminal' && x.nameEl);
  if (!ps.length) return;
  const label = (panes.get(tab.focus) || ps[0]).label();
  let prevDir = null;
  let relink = false;
  for (const x of ps) {
    const state = paneHeadState({
      paneCount: keys.length,
      rich: x.el.classList.contains('pane-rich'),
      name: x.nameEl.textContent,
      label,
      dir: x.dirEl.textContent,
      prevDir,
      status: !x.st.hidden,
      tag: (!x.tagEl.hidden && !!x.tagEl.textContent.trim()) || !x.permEl.hidden,
      remote: !x.remoteEl.hidden,
      usage: !x.usageEl.hidden,
      check: !x.checkEl.hidden,
      change: !x.changeBtn.hidden,
      members: !x.membersBtn.hidden,
      bcast: !x.bcastBtn.hidden,
      gitOp: !x.gitOpEl.hidden,
      badge: !!x.head?.querySelector('.bw-busy, .mc-busy'),
    });
    if (x.nameEl.hidden !== state.hideName) x.nameEl.hidden = state.hideName;
    const dirHidden = state.hideDir && x.dirEl.parentNode === x.head;
    if (x.dirEl.hidden !== dirHidden) x.dirEl.hidden = dirHidden;
    const wasHeadless = x.el.classList.contains('headless');
    if (wasHeadless !== state.headless) {
      if (x.linkCurrent) relink = true;
      x.el.classList.toggle('headless', state.headless);
    }
    prevDir = x.dirEl.textContent;
  }
  if (relink) renderTabs(); // the link marker moves between the header and the tab
}
// 小 × 跟着窗格所在标签实际渲染出来的窗格数走（借来的浏览器窗格也在这个
// tabview 的 DOM 里，一并计入）；浮动终端里的那个由 CSS 隐藏，浮层自己有
// 「放回原位置」。每个 renderTab 后跑一次。
function syncPaneCloseButtons(views = null) {
  const list = views || document.querySelectorAll('.term-tabview');
  for (const view of list) {
    if (!view) continue;
    const slots = view.querySelectorAll('.floating-terminal-slot').length;
    const count = view.querySelectorAll('.pane').length - slots;
    const show = paneCloseVisible({ paneCount: count });
    for (const btn of view.querySelectorAll(PANE_CLOSE_SEL)) if (btn.hidden !== !show) btn.hidden = !show;
  }
  syncTermBodyRail(bodyEl);
}
function buildNode(tab, n) {
  if (n.k) {
    const p = panes.get(paneKey(n));
    if (!p) return h('div.pane', h('div.ctx-empty', '窗格不可用'));
    if (isFloating(p)) return floating.slot();
    p.el.classList.toggle('focused', tab.focus === paneKey(n));
    p.el._paneMount = { pane: p, generation: p.mountGeneration };
    let node = p.el;
    for (const pending of pendingSplits.get(p.key) || []) {
      if (pending.tab !== tab) continue;
      pending.a = h('div.split-child', { style: { flex: '0.5 1 0' } }, node);
      pending.b = h('div.split-child', { style: { flex: '0.5 1 0' } }, pending.el);
      pending.sash = h('div.pane-divider', { 'aria-hidden': 'true' });
      node = pending.box = h('div.split.' + pending.dir, pending.a, pending.sash, pending.b);
    }
    return node;
  }
  const a = h('div.split-child', { style: { flex: `${n.r} 1 0` } }, buildNode(tab, n.a));
  const b = h('div.split-child', { style: { flex: `${1 - n.r} 1 0` } }, buildNode(tab, n.b));
  const sash = splitDivider(n, tab);
  const box = h('div.split.' + n.d, a, sash, b);
  // Only a direct Agent/browser pair may share the composer area. A moved
  // browser, nested split or borrowed page keeps the normal pane layout.
  if (n.d === 'h' && n.a.k === 'terminal' && n.b.k === 'browser' && panes.get(paneKey(n.b))?.st.terminal === n.a.id) {
    box.classList.add('browser-pair');
  }
  box._splitMount = { node: n, d: n.d, r: n.r, a, sash, b };
  bindSplitDivider(sash, n, a, b, box);
  return box;
}
function splitDivider(n, tab) {
  return h('div.pane-divider', { role: 'separator', tabindex: '0', title: '拖动调整大小，双击均分窗格', 'aria-orientation': n.d === 'h' ? 'vertical' : 'horizontal', 'aria-label': '调整终端拆分', 'aria-valuenow': Math.round(n.r * 100), 'aria-valuemin': 10, 'aria-valuemax': 90, ondblclick: (e) => equalizeTab(e?.currentTarget?.closest?.('.term-tabview')?._tab || tab) });
}
function bindSplitDivider(sash, n, a, b, box) {
  const curNode = () => box._splitMount?.node || n;
  dragSash(sash, n.d === 'h', (ratio) => {
    const node = curNode();
    node.r = ratio;
    if (box._splitMount) box._splitMount.r = ratio;
    a.style.flex = `${ratio} 1 0`;
    b.style.flex = `${1 - ratio} 1 0`;
    sash.setAttribute('aria-valuenow', Math.round(ratio * 100));
    saveUi();
  }, () => box.getBoundingClientRect(), () => saveUiNow(), () => curNode().r);
}
// generic draggable sash; horizontal = splits along x
export function dragSash(sash, horizontal, apply, rect, done, current) {
  sash.addEventListener('pointerdown', (e) => {
    e.preventDefault();
    const startX = e.clientX || 0, startY = e.clientY || 0;
    let moved = false, r = null;
    trackPointer(sash, e, {
      move: (ev) => {
        if (!moved) {
          const dx = Math.abs((ev.clientX ?? startX) - startX);
          const dy = Math.abs((ev.clientY ?? startY) - startY);
          if (dx < 2 && dy < 2) return;
          moved = true;
          sash.classList.add('drag');
          document.body.classList.add('dragging');
          r = rect();
        }
        if (horizontal ? !r.width : !r.height) return;
        const ratio = horizontal ? (ev.clientX - r.left) / r.width : (ev.clientY - r.top) / r.height;
        apply(Math.min(0.9, Math.max(0.1, ratio)));
      },
      end: () => {
        if (!moved) return;
        sash.classList.remove('drag');
        document.body.classList.remove('dragging');
        resizeGate.dragEnded();
        done?.();
      },
    });
  });
  sash.addEventListener('keydown', (e) => {
    const step = { ArrowLeft: -0.03, ArrowUp: -0.03, ArrowRight: 0.03, ArrowDown: 0.03 }[e.key];
    if (!step || !current) return;
    e.preventDefault();
    apply(Math.min(0.9, Math.max(0.1, current() + step)));
    done?.();
  });
}
export function sessionDirectory(ctx = cur()) {
  const pane = focusedPane();
  const dirs = contextRoots(app.ws, ctx);
  // A shell can cd out of a workspace. Never inherit that directory or a
  // remote shell's path for a new agent on this host.
  const active = pane?.ctx === ctx && !pane.info?.remote && (pane.oscCwd || pane.info?.cwdNow || pane.info?.cwd);
  if (active && dirs.some((p) => within(active, p) && !app.ws.roots.find(r => r.path === p)?.missing)) return active;
  return defaultRoot(ctx);
}
function startForm(ctx, cwd, draft = null) {
  const focus = focusRef();
  const dirs = contextRoots(app.ws, ctx);
  const valid = () => body.isConnected && !body.closest('[hidden]') && stillFocused(focus) && ctx === cur() && contextRoots(app.ws, ctx).some((p) => within(cwd, p));
  const start = sessionStart({
    ...focus, ctx, cwd, recent: recentCLIs(), valid,
    loadModelCandidates: async () => {
      try {
        const res = await apiFor(focus.hostID).modelTiers();
        return Array.isArray(res?.tiers) ? res.tiers : [];
      } catch { return []; }
    },
    configure: async () => {
      if (!valid()) return;
      const { addCliDialog } = await import('./add-cli.js');
      if (valid() && await addCliDialog() && valid()) {
        if (draft) { draft.refresh(); }
        else { body.parentElement.remove(); renderEmpty(ctx); }
      }
    },
    launch: async (profile, autonomy, text, openingImages, model = '') => {
      let accepted = false;
      const brief = taskBrief(app.ws, cwd);
      const result = await newAgent(profile, cwd, {
        ctx, autonomy, valid, openingImages,
        ...(model ? { model } : {}),
        prompt: brief && !text.trim() && openingImages.length ? brief.body : briefPrompt(brief, text),
        onAccepted: () => { accepted = true; },
      });
      if (result?.id && stillFocused(focus) && ctx === cur() && focusedPane()?.id === result.id) {
        panes.get(termKey(result.id))?.chat?.setActive(true, true);
      }
      return accepted;
    },
    done: () => {
      draft?.close(false);
      if (stillFocused(focus) && ctx === cur()) focusActive();
    },
  });
  const { name, sub } = contextLabel(app.ws, ctx);
  const project = startProjectName();
  const root = dirs.filter((p) => within(cwd, p)).sort((a, b) => b.length - a.length)[0];
  const directory = root ? basename(root) + cwd.slice(root.length) : cwd;
  const trail = [...new Set([project, app.ws.name, name, sub, directory].filter(Boolean))];
  const body = h('section.session-start',
    h('div.start-sail', { 'aria-hidden': 'true' }),
    h('div.start-location', { title: cwd }, trail.map((part) => h('span', part))),
    h('h2', '今天想完成什么？'), start);
  return body;
}

// Keep the draft in a transient tab. The saved tab tree changes only when the
// session is accepted. A directory owns its draft even after this view closes.
export function openSession() {
  const ctx = cur();
  if (!ctx || !defaultRoot(ctx)) return false;
  if (pendingNewTab?.draft && pendingNewTab.ctx === ctx) { pendingNewTab.input.focus(); return true; }
  const s = space(ctx);
  const input = s.el.querySelector(':scope > .ctx-empty .start-input');
  if (input && !ctxUi(ctx).tabs.length) { input.focus(); return true; }

  const cwd = sessionDirectory(ctx);
  const hostID = activeHostID();
  const own = pendingNewTabs.bound(hostID);
  const page = h('div.ctx-empty.start-home.start-page');
  const draft = {
    id: 'draft-' + (++pendingNewSerial), hostID, ctx, cwd, selected: true, draft: true,
    el: h('div.term-tabview', { role: 'tabpanel', 'aria-label': '新会话' }, page),
    refresh() {
      page.querySelector?.('.start-box')?._dispose?.();
      page.replaceChildren(startForm(ctx, cwd, draft));
      draft.input = page.querySelector('.start-input');
      draft.input.focus();
    },
    drop() {
      page.querySelector?.('.start-box')?._dispose?.();
      own.delete(draft.id);
      draft.el.remove();
      if (pendingNewTab === draft) pendingNewTab = null;
    },
    close(restore = true) {
      draft.drop();
      if (!stillFocused(focus) || ctx !== cur()) return;
      renderContext(ctx);
      if (restore && !focusActive()) focusEmpty(ctx);
    },
  };
  const focus = focusRef();
  page.addEventListener('keydown', e => {
    if (e.key !== 'Escape' || isImeOwned(e) || e.defaultPrevented || e.target.tagName === 'SELECT') return;
    e.preventDefault();
    e.stopPropagation();
    draft.close();
  });
  if (pendingNewTab) {
    pendingNewTab.selected = false;
    pendingNewTab.drop?.();
  }
  for (const el of s.tabEls.values()) {
    if (!el.hidden && el._tab) {
      for (const key of leafKeys(el._tab.tree)) {
        const p = panes.get(key);
        p?.deactivate?.();
        p?.chat?.parkScrollState?.();
      }
    }
  }
  own.set(draft.id, draft);
  pendingNewTab = draft;
  s.el.append(draft.el);
  renderContext(ctx);
  draft.refresh();
  return true;
}

function startProjectName() {
  return app.projects.find(p => p.id === app.ws.projectId)?.name;
}

function terminalStart(ctx, cwd, profile) {
  const focus = focusRef();
  const { name, sub } = contextLabel(app.ws, ctx);
  const context = [...new Set([startProjectName(), app.ws.name, sub].filter(part => part && part !== name))];
  const primary = h('button.btn.primary.start-terminal', { type: 'button', title: `在 ${cwd} 新建终端`, onclick: () => newTerminal(cwd) },
    icon('terminal'), '新建终端', h('kbd', shortcutOf('newTerminal')));
  const launch = h('div.start-launch', primary);
  if (profile) {
    const label = cliLabel(profile.name);
    const button = h('button.btn.start-again', {
      type: 'button', title: `在 ${cwd} 启动 ${label} · ${levelOf('full').label}`,
      onclick: async () => {
        button.disabled = true;
        const valid = () => button.isConnected && stillFocused(focus) && ctx === cur() && cwd === defaultRoot(ctx);
        try {
          await newAgent(profile.name, cwd, { ctx, valid, prompt: briefPrompt(taskBrief(app.ws, cwd)) });
        } finally {
          button.disabled = false;
        }
      },
    }, cliLogo(profile.name, profile.engine), h('span', `打开 ${label}`));
    launch.append(button);
  }
  return h('section.session-start.start-shell',
    h('div.start-location', { title: cwd }, context.map(part => h('span', part))),
    h('h2', { title: cwd }, name), launch);
}

function renderEmpty(ctx) {
  const s = space(ctx);
  const prev = s.el.querySelector(':scope > .ctx-empty');
  if (ctxUi(ctx).tabs.length || ctx !== cur() || pendingNewTab?.draft && pendingNewTab.ctx === ctx) { prev?.querySelector?.('.start-box')?._dispose?.(); prev?.remove(); return; }
  const [closed] = groupClosed(readClosed());
  const terminalMode = app.settings.workspaceMode === 'terminal';
  const cwd = defaultRoot(ctx);
  const recent = recentCLIs();
  const profile = terminalMode && cwd && recent.length ? lastCLI(cachedProfiles() || [], recent) : null;
  const signature = JSON.stringify([
    terminalMode, activeHostID(), app.wsId, startProjectName(), app.ws.name, ctx, contextLabel(app.ws, ctx), cwd,
    recent, profile?.name, profile?.engine, focusPaths(app.ws).length, closed?.id,
  ]);
  if (prev?.dataset.signature === signature) return;
  const keepFocus = prev?.contains(document.activeElement);
  prev?.querySelector?.('.start-box')?._dispose?.();
  prev?.remove();
  const open = (title, run, command, cls = '') => h('button.btn.start-link' + cls, { type: 'button', title, onclick: run },
    title, command ? h('kbd', shortcutOf(command)) : null);
  const form = terminalMode ? terminalStart(ctx, cwd, profile) : startForm(ctx, cwd);
  form.append(h('div.start-actions',
    terminalMode ? open('新会话', openSession, 'newSession') : open('新建终端', () => newTerminal(), 'newTerminal', '.start-terminal'),
    open('高级启动', (e) => openAddMenu(e.currentTarget, { agentsOnly: true }), 'newAgent'),
    focusPaths(app.ws).length ? null : open('添加仓库…', () => bus.emit('choose-focus', app.wsId)),
    closed ? open(`重新打开「${closedHeadName(closed)}」`, () => reopenLastClosed(), 'reopenClosedTerminal', '.reopen-closed') : null));
  s.el.append(h('div.ctx-empty.start-home', { dataset: { signature } }, form));
  if (keepFocus) form.querySelector('.start-input, .start-terminal').focus();
}
function renderContext(ctx, changedTabs = null) {
  const s = space(ctx);
  const t = ctxUi(ctx);
  if (s.tabEls.size) {
    const liveTabIds = new Set(t.tabs.map((x) => x.id));
    for (const [id, el] of s.tabEls) if (!liveTabIds.has(id)) { el.remove(); s.tabEls.delete(id); }
  }
  // Local pane edits identify the changed tabs directly. Other callers still
  // reconcile every tab; a first visit also mounts any views not drawn yet.
  for (const tab of t.tabs) {
    if (!changedTabs || changedTabs.includes(tab) || !s.tabEls.has(tab.id)) renderTab(ctx, tab, false);
    else {
      const el = s.tabEls.get(tab.id);
      const hidden = tab.id !== t.active || !!(pendingNewTab?.selected && pendingNewTab.ctx === ctx);
      if (el.hidden !== hidden) {
        el.hidden = hidden;
        if (!hidden && ctx === cur() && typeof panes !== 'undefined' && typeof leafKeys === 'function' && tab?.tree) {
          const zk = typeof zoomKey === 'function' ? zoomKey(tab) : null;
          for (const k of leafKeys(tab.tree)) {
            if (zk && k !== zk) continue;
            const p = panes.get(k);
            if (p && (typeof isFloating !== 'function' || !isFloating(p))) {
              if (p._updateDirty) { p._updateDirty = false; p.update?.(); }
              if (p.chat && !p.chat.disposed) p.chat.onReveal?.();
            }
          }
          refitRevealedTab(ctx, tab, el);
        }
      }
    }
  }
  // Reconcile every view once, after the complete context update (including
  // borrowed panes), instead of scanning all tabs again for each tab.
  syncPaneCloseButtons(s.tabEls.values());
  for (const pending of pendingNewTabs.values()) if (pending.ctx === ctx) pending.el.hidden = !pending.selected;
  renderEmpty(ctx);
  if (ctx === cur()) renderTabs();
}

function activate(tabId) {
  const { revealLatest = false, suppressRevealKey = null, suppressSeen = false } = arguments[1] || {};
  const t = T();
  const tab = t.tabs.find((x) => x.id === tabId);
  if (tab && (t.active !== tabId || pendingNewTab?.selected && pendingNewTab.ctx === cur())) noteTabSwitch(tab, 'request');
  if (pendingNewTab?.ctx === cur()) {
    pendingNewTab.selected = false;
    pendingNewTab.el.hidden = true;
    pendingNewTab.drop?.();
  }
  const unreadPanes = new Set();
  if (tab && typeof panes !== 'undefined' && typeof leafKeys === 'function' && tab.tree) {
    for (const k of leafKeys(tab.tree)) {
      const p = panes.get(k);
      if (p?.unread?.()) unreadPanes.add(p);
    }
  }
  // Switching workspaces recreates the reader. Persist the source tab in
  // its layout so returning, closing and quoting code use the same session.
  if (tab?.tree?.k === 'file' && t.active && t.active !== tabId) tab.tree.returnTab = t.active;
  t.active = tabId;
  const s = space(cur());
  const view = s.tabEls.get(tabId);
  const wasHidden = !!view?.hidden;
  for (const [id, el] of s.tabEls) {
    if (id !== tabId && !el.hidden && el._tab?.tree && typeof panes !== 'undefined' && typeof leafKeys === 'function') {
      for (const k of leafKeys(el._tab.tree)) {
        const p = panes.get(k);
        p?.deactivate?.();
        p?.closeHints?.();
        if (p?.chat && !p.chat.disposed && (typeof isFloating !== 'function' || !isFloating(p))) p.chat.parkScrollState?.();
      }
    }
    el.hidden = id !== tabId;
  }
  if (tab && view && !view.hidden) {
    if (typeof panes !== 'undefined' && typeof leafKeys === 'function' && tab.tree) {
      const focusedKey = tab.focus || leafKeys(tab.tree)[0];
      const zk = typeof zoomKey === 'function' ? zoomKey(tab) : null;
      for (const k of leafKeys(tab.tree)) {
        if (suppressRevealKey && k === suppressRevealKey) continue;
        if (zk && k !== zk) continue;
        const p = panes.get(k);
        if (!p || (typeof isFloating === 'function' && isFloating(p))) continue;
        if (p._updateDirty) { p._updateDirty = false; p.update?.(); }
        if (!p.chat || p.chat.disposed) continue;
        const wantLatest = (revealLatest && k === focusedKey)
          || (unreadPanes.has(p) && (wasHidden || k === focusedKey))
          || (wasHidden && p.chat.tailEnd !== undefined);
        if (wantLatest) {
          if (typeof p.chat.revealLatest === 'function') p.chat.revealLatest();
          else p.chat.onReveal?.();
        } else if (wasHidden) {
          p.chat.onReveal?.();
        }
      }
    }
    noteTabSwitch(tab, 'reveal');
    // A new tab can be selected before it mounts. renderTab schedules
    // its first refit when the view exists.
    refitRevealedTab(cur(), tab, view);
  }
  (typeof saveUi === 'function' ? saveUi : saveUiNow)();
  renderTabs();
  if (tab) {
    if (!suppressSeen && typeof panes !== 'undefined') {
      const fp = panes.get(tab.focus || leafKeys(tab.tree)[0]);
      const activeNow = typeof windowActive === 'function'
        ? windowActive(fp)
        : (() => {
            if (typeof document === 'undefined' || document.hidden) return false;
            if (!(typeof document.hasFocus !== 'function' || document.hasFocus() || (typeof nativeWindowKey !== 'undefined' && nativeWindowKey === true))) return false;
            const isFloat = !!fp && (
              (typeof floating !== 'undefined' && floating?.pane === fp)
              || (typeof isFloating === 'function' && isFloating(fp))
              || (typeof floating !== 'undefined' && !!floating?.owns?.(fp))
              || fp.floating === true
            );
            if (isFloat) return typeof floating === 'undefined' || !floating || typeof floating.visible !== 'function' || !!floating.visible(fp);
            return !(typeof centerOccluded === 'function' ? centerOccluded() : (() => {
              const m = document.getElementById?.('main'), o = document.getElementById?.('overview');
              if (o && o === m) return false;
              return !!m?.classList?.contains?.('settings-active') || !!(o && !o.hidden);
            })());
          })();
      if (activeNow && fp?.unread?.()) markSeen(fp);
    }
    bgPump(); // a hidden tab the queue has not reached connects first
  }
}
// ---------- deferred focus ownership ----------
// A deferred terminal focus only runs when the keyboard owner is unchanged
// since the request (or focus is loose). A palette/dialog/composer/rename
// input that took focus in between wins; a stale animation-frame callback must
// not yank it back. This is the same "focus only if unclaimed" rule Orca uses
// for its terminal tab surface, without enumerating every user input.
// owner lets an async caller (rename save) keep the owner captured before the
// await; valid rejects a callback whose pane/tab/context is already gone.
let pendingFocusFrames = [];
function focusNextFrame(fn, { owner, valid } = {}) {
  for (const id of pendingFocusFrames) cancelAnimationFrame(id);
  pendingFocusFrames = [];
  const scheduled = document.activeElement;
  const id = requestAnimationFrame(() => {
    pendingFocusFrames = pendingFocusFrames.filter((x) => x !== id);
    if (valid && !valid()) return;
    const active = document.activeElement;
    const loose = active === null || active === document.body || active === document.documentElement;
    const replaced = active !== scheduled && !scheduled?.isConnected && sameLogicalFocusTarget(active, scheduled);
    if (!replaced && (owner !== undefined ? active !== owner && !loose : active !== scheduled && !loose)) return;
    fn();
  });
  pendingFocusFrames.push(id);
}
// True between a terminal focus request and its animation frame.
export const terminalFocusPending = () => pendingFocusFrames.length > 0;
function focusActive({ owner } = {}) {
  if (pendingNewTab?.selected && pendingNewTab.ctx === cur()) { pendingNewTab.input?.focus(); return true; }
  const t = T();
  const tab = t?.tabs.find((x) => x.id === t.active);
  if (!tab) return false;
  const redirectPreviewPair = (pane) => {
    if (pane?.kind === 'browser' && pane.compact && !pane.st?.detached && pane.st?.terminal
      && tab.tree?.d === 'h' && tab.tree.a?.k === 'terminal' && tab.tree.a.id === pane.st.terminal
      && tab.tree.b?.k === 'browser' && tab.tree.b.id === pane.id
      && (typeof zoomKey !== 'function' || zoomKey(tab) !== pane.key)) {
      const tp = panes.get(termKey(pane.st.terminal));
      const canPreview = pane.isPreviewing?.()
        || ((!pane.started || pane._updateDirty) && typeof app !== 'undefined' && app?.settings?.workspaceMode === 'session' && app?.settings?.browserPreview !== false && !!tp?.chat?.active);
      if (tp && (typeof isFloating !== 'function' || !isFloating(tp)) && canPreview) {
        if (typeof onFocus === 'function') onFocus(tp.key);
        else tab.focus = tp.key;
        return tp;
      }
    }
    return pane;
  };
  let p = redirectPreviewPair(panes.get(tab.focus || leafKeys(tab.tree)[0]));
  // A double-click's first click schedules this; the rename input or any
  // other control that takes focus in between wins over this stale request.
  focusNextFrame(() => {
    const target = redirectPreviewPair(p);
    if (target !== p && (!target?.el?.isConnected || target.ctx !== cur() || T()?.active !== tab.id)) return;
    target?.focus();
  }, { owner, valid: () => !!p?.el?.isConnected && p.ctx === cur() && T()?.active === tab.id });
  return true;
}
export const focusCurrent = () => focusActive();
// The last tab hands keyboard focus to the new session composer.
function focusEmpty(ctx, { owner } = {}) {
  focusNextFrame(() => spaces.get(ctx)?.el.querySelector(':scope > .ctx-empty :is(.start-input, .start-terminal)')?.focus(), { owner, valid: () => ctx === cur() && !ctxUi(ctx).tabs.length });
}
// Focus a terminal anywhere in the current workspace (switching context if needed).
export function focusTerminal(id, { intent = beginNavigation(), valid = () => true, revealLatest = false } = {}) {
  if (!intent() || !valid()) return false;
  const key = termKey(id);
  const p = panes.get(key);
  if (!p) return false;
  const wasUnread = !!p.unread?.();
  const wantLatest = !!(revealLatest || wasUnread || p.chat?.tailEnd !== undefined);
  if (isFloating(p)) {
    const shown = floating.show();
    if (shown && wantLatest && p.chat && !p.chat.disposed) p.chat.revealLatest?.();
    return shown;
  }
  const tab = tabOf(p.ctx, key);
  if (!tab) return false;
  if (typeof document !== 'undefined' && (!!document.getElementById?.('main')?.classList?.contains?.('settings-active') || !!(document.getElementById?.('overview') && !document.getElementById('overview').hidden))) bus.emit('reveal-center');
  const owner = document.activeElement;
  if (p.ctx !== cur()) bus.emit('want-context', p.ctx, { intent });
  tab.focus = key;
  activate(tab.id, wantLatest ? { suppressRevealKey: key } : undefined);
  renderTab(p.ctx, tab);
  if (p._updateDirty) { p._updateDirty = false; p.update?.(); }
  if (wantLatest && p.chat && !p.chat.disposed) p.chat.revealLatest?.();
  const current = () => intent() && valid() && !!p.el?.isConnected && p.ctx === cur() && T()?.active === tab.id;
  if (!current()) return true;
  const active = document.activeElement;
  const loose = active === null || active === document.body || active === document.documentElement;
  const replaced = active !== owner && !owner?.isConnected && sameLogicalFocusTarget(active, owner);
  if (active !== owner && !loose && !replaced) return true;
  // The next native key already belongs to this terminal. Hand off its
  // mounted textarea now; keep warm output/refit work on the existing frame.
  // A cold/released view must open now to establish its input owner first.
  if (p.chat?.active || !p.term?.textarea?.isConnected) p.focus();
  else {
    p.focusInput();
    focusNextFrame(() => p.focus(), { valid: current });
  }
  return true;
}
// API/CLI session launches create a PTY, not this window's tabs. Navigation
// attaches that existing PTY through the same path as a history launch.
export async function openTerminal(id, { hostID = activeHostID(), ws = app.wsId, context = null, requireAlive = false, valid = () => true, intent = beginNavigation(), revealLatest = false } = {}) {
  const ui = app.ui, ctx = cur();
  const current = () => intent() && stillFocused({ hostID, wsID: ws }) && app.ui === ui && cur() === ctx && valid();
  if (!id || !ws || !current()) return false;
  const pane = paneOf(id, hostID);
  if (pane) {
    if (pane.ws !== ws || !sameHostID(pane.hostID, hostID) || (context && pane.ctx !== context)) return false;
    if (requireAlive && !pane.info.alive) { toast('这个终端已经退出；Agent 可从历史会话恢复', 'warn'); return false; }
    if (focusTerminal(id, { intent, valid, revealLatest })) return true;
  }
  if (workspaceStatus() !== 'ready') { toast('终端列表尚未读取成功，请重试', 'warn'); return false; }
  let info;
  try { info = await apiFor(hostID).terminal(id); }
  catch (e) {
    if (!current()) return false;
    if (e.status === 404) {
      forgetTerminal(id, hostID);
      toast('这个终端已经关闭；Agent 可从历史会话恢复', 'warn');
    } else toastError('打开终端失败：', e);
    return false;
  }
  if (!current()) return false;
  if (!info || info.id !== id || typeof info.alive !== 'boolean') {
    toast('读取到的终端信息无效，请重试', 'err');
    return false;
  }
  if (info.ws !== ws || (info.hostID && !sameHostID(info.hostID, hostID))) {
    toast('这个终端不属于目标主机或工作区', 'warn');
    return false;
  }
  if (context && info.context !== context) { toast('这个终端的上下文已变化，请重新选择', 'warn'); return false; }
  if (info.alive !== true) { toast('这个终端已经退出；Agent 可从历史会话恢复', 'warn'); return false; }
  if (!adoptTerminal({ ...info, hostID }, { placement: 'tab' }) || !focusTerminal(id, { intent, valid, revealLatest })) {
    toast('无法打开这个终端的标签', 'warn');
    return false;
  }
  return true;
}
// N7: a press on a sidebar row of a terminal in the context on screen shows
// its tab in the press's own frame; the click that follows focuses it
// (focusTerminal). The strip is a press-deferred render (press.js), so only
// its selected marks are moved here; the deferred render repaints it after the
// press. Returns the undo for a press that ends without that click (a drag,
// a release elsewhere), or null when nothing was changed.
export function showOnPress(id) {
  const key = termKey(id);
  const p = panes.get(key);
  const t = T();
  if (!p || !t || p.ctx !== cur() || workspaceStatus() !== 'ready') return null;
  if (pendingNewTab?.selected && pendingNewTab.ctx === cur()) return null; // activate() would drop the placeholder
  const tab = tabOf(p.ctx, key);
  if (!tab || t.active === tab.id) return null;
  const prev = t.active;
  const show = (tabId) => {
    activate(tabId, { suppressSeen: true });
    for (const el of tabsEl.querySelectorAll('.tab[data-tab]')) el.setAttribute('aria-selected', String(el.dataset.tab === tabId));
  };
  show(tab.id);
  return () => { if (T() === t && t.active === tab.id && t.tabs.some((x) => x.id === prev)) show(prev); };
}
// The terminal the workspace view is showing: the active tab's focused pane.
// The sidebar's current row follows this identity, not the DOM focus, so a
// repaint or an Agent event cannot leave the highlight on a stale row.
export function currentTerminalId(ctx = cur()) {
  const t = ctxUi(ctx);
  const tab = t?.tabs.find((x) => x.id === t.active);
  const key = tab?.focus || leafKeys(tab?.tree)[0];
  return key && key.startsWith('terminal:') ? key.slice('terminal:'.length) : null;
}
// UX-C03 「回到上一个终端」: the most recent other terminal than the one on
// screen, with `from` (the one on screen, or null) for landedOn. A terminal of
// this workspace that is no longer listed is skipped and forgotten; one of
// another workspace is checked after its switch (focusTerminal).
export function previousTerminal() {
  const hostID = activeHostID();
  const current = currentTerminalId();
  const r = previousOf(recentTerms.get('all') || [], current, (x) => x.ws !== app.wsId || panes.has(termKey(x.id)));
  recentTerms.set('all', r.list);
  return r.target && { ...r.target, hostID, from: current ? { ws: app.wsId, ctx: cur(), id: current } : null };
}
// The switcher borrows this same MRU; titles and liveness come from the host's
// current terminal metadata rather than snapshots stored at focus time.
export const recentTerminals = (hostID = activeHostID()) => (recentTerms.bound(hostID).get('all') || []).map((x) => ({ ...x, hostID }));
export function landedOn(from, { ws, ctx, id, hostID = activeHostID() }) {
  const recent = recentTerms.bound(hostID);
  recent.set('all', landed(recent.get('all') || [], from, { ws, ctx, id }));
}
export function forgetTerminal(id, hostID = activeHostID()) {
  const recent = recentTerms.bound(hostID);
  recent.set('all', forget(recent.get('all') || [], id));
}
// ⌘n: ⌘1–⌘8 the Nth tab of this context, ⌘9 the last (FT58-04).
export function focusTab(n) {
  const tabs = T()?.tabs || [];
  const tab = tabs[tabIndexForDigit(n, tabs.length)];
  if (!tab) return false;
  activate(tab.id);
  focusActive();
  return true;
}
// ⌘⇧] / ⌘⇧[ and ⌃Tab / ⌃⇧Tab (MAC-08): the neighbouring tab, wrapping.
export function cycleTab(step) {
  const t = T();
  if (!t) return false;
  const next = stepTab(t.tabs.map((x) => x.id), t.active, step);
  if (next && next !== t.active) activate(next);
  focusActive();
  return true;
}
// ⌘⌥←→↑↓ (MAC-08): focus the split pane on that side of the focused one in
// the active tab. At the tab's edge nothing moves.
export function focusPaneToward(dir) {
  const t = T();
  const tab = t?.tabs.find((x) => x.id === t.active);
  if (!tab) return false;
  exitPaneZoom(tab); // the neighbours are measured on the restored layout
  const keys = leafKeys(tab.tree);
  const owner = document.activeElement?.closest?.('.pane')?.dataset?.pane;
  const from = keys.includes(owner) ? owner : (tab.focus || keys[0]);
  const rects = keys.map((key) => {
    const r = panes.get(key)?.el?.getBoundingClientRect();
    return r ? { key, left: r.left, top: r.top, right: r.right, bottom: r.bottom } : null;
  }).filter(Boolean);
  const to = paneToward(rects, from, dir);
  if (!to) return true;
  tab.focus = to;
  saveUiNow();
  renderTab(cur(), tab);
  focusActive();
  return true;
}

// ---------- connecting hidden terminals (W1) ----------
// A pane's io stream is not opened by its constructor. The visible tab's panes
// connect first (connectShown, or ensureOpen), together with the next tab's
// terminal (connectNext); the other hidden panes of every
// workspace this page knows connect one at a time from this queue once those
// are live, so a later switch to one of them shows its screen at once and its
// title and exit keep following the stream, as they did when every terminal
// connected on creation. A pane connects once per page load: a parked pane
// keeps its socket across workspace switches (clearWorkspaceView), and only a
// page reload or a pool eviction (termpool.js) ever connects it again. Pacing
// rules: termconnect-model.js.
const bg = { armed: false, timer: 0, at: 0, started: new Set(), deferFrom: 0, lastInputAt: -Infinity, lastOutputAt: -Infinity, shown: new Set(), shownAt: -Infinity };
const termPane = (p) => p?.kind === 'terminal' && !p.released;
// a stream that is still opening or replaying its first screen
const streaming = (p) => { const st = p.sock?.state; return st === 'idle' || st === 'connecting' || st === 'retry' || (st === 'open' && !!p.syncing); };
const visiblePanes = () => {
  const t = activeTab(), zk = typeof zoomKey === 'function' ? zoomKey(t) : null;
  return [...new Set([...tabPanes(t).filter((p) => !isFloating(p) && (!zk || p.key === zk)), ...(floating?.pane && !floating.state.collapsed ? [floating.pane] : [])])].filter((p) => p && !p.released);
};
const shownPanes = () => visiblePanes().filter(termPane);
// Panes still without a stream, in the order they should get one: the tabs
// after the active one (the likeliest next switch), the rest of this
// workspace, then parked panes of other workspaces.
function bgQueue() {
  const out = [], seen = new Set();
  const add = (p) => { if (termPane(p) && !p.sock && !seen.has(p)) { seen.add(p); out.push(p); } };
  const t = T();
  const tabs = t?.tabs || [];
  const at = tabs.findIndex((x) => x.id === t.active);
  for (let k = 1; k <= tabs.length; k++) for (const p of tabPanes(tabs[(at + k) % tabs.length])) add(p);
  for (const p of panes.values()) add(p);
  // Parked panes of the host on screen only: a host the page left was retired
  // (retireHost) and must not get its streams back in the background.
  for (const p of pool.panes.values()) if ((p.hostID || activeHostID()) === activeHostID()) add(p);
  return out;
}
const bgNoteInput = () => { bg.lastInputAt = performance.now(); };
// The pane itself, not its key: `terminal:<id>` repeats between hosts.
function bgNoteOutput(pane) {
  if (!bg.armed) return;
  const now = performance.now();
  if (now - bg.shownAt > 100) { bg.shown = new Set(shownPanes()); bg.shownAt = now; }
  if (bg.shown.has(pane)) bg.lastOutputAt = now;
}
function bgSchedule(ms) {
  const at = performance.now() + ms;
  if (bg.timer && bg.at <= at) return;
  clearTimeout(bg.timer);
  if (!bg.armed) { bg.armed = true; bg.deferFrom = performance.now(); }
  bg.at = at;
  bg.timer = setTimeout(bgRun, ms);
}
// Something changed that the queue cares about: a stream went live or failed,
// a tab was shown, panes were created. Coalesced into one run. What is shown
// may have changed, so the next output looks it up again instead of using the
// set cached for the previous tab or workspace.
const bgPump = () => { bg.shownAt = -Infinity; bgSchedule(0); };
function bgRun() {
  bg.timer = 0;
  const late = Math.max(0, performance.now() - bg.at);
  connectShown();
  const shown = shownPanes();
  for (const p of [...bg.started]) if (!streaming(p) || shown.includes(p)) bg.started.delete(p);
  const queue = bgQueue();
  if (!queue.length) {
    bg.armed = false;
    // Output only refreshes this cache while the queue is armed. Once done,
    // it must not keep a subsequently closed visible pane and its DOM alive.
    bg.shown.clear();
    return;
  }
  const now = performance.now();
  const d = nextBackground({
    now, queued: queue.length, inflight: bg.started.size, visiblePending: shown.some(streaming),
    lastInputAt: bg.lastInputAt, lastOutputAt: bg.lastOutputAt, deferFrom: bg.deferFrom, late,
  });
  bg.deferFrom = d.deferFrom;
  if (d.start) {
    bg.started.add(queue[0]);
    queue[0].connect();
    bgSchedule(0); // the next slot, one task later
  } else bgSchedule(d.wait);
}
function connectShown() { for (const p of shownPanes()) if (!p.sock) p.connect(); }
// The one hidden terminal that connects together with the visible ones: the
// first of the tab after the active one, the likeliest next switch. Its
// handshake queues right behind the visible tab's (Chrome opens WebSockets to
// one host one at a time, in creation order, so created later it waits for
// every socket the switch opens in between: the watchers, the editor), the
// way it did when every terminal connected on creation. It counts as one of
// the two background connections.
function connectNext() {
  const t = T();
  const tabs = t?.tabs || [];
  const at = tabs.findIndex((x) => x.id === t?.active);
  if (tabs.length < 2 || at < 0) return;
  const p = tabPanes(tabs[(at + 1) % tabs.length]).find((x) => termPane(x) && !x.sock);
  if (!p) return;
  bg.started.add(p);
  p.connect();
}
// e2e: what is left to connect, and what is connecting right now
export const backgroundConnections = () => ({ queued: bgQueue().length, inflight: [...bg.started].filter(streaming).length, armed: bg.armed });
// Diagnostics (perf bench / e2e): how the output batch behaved.
export const termBatchStats = () => ({ ...termBatch.stats, queued: termBatch.queued, panes: termBatch.size });
export const liveTerminals = () => ({ live: pool.live().length, max: pool.max }); // FT65-05: live xterms

// ---------- workspace / context switching ----------
// Keep the previous workspace's terminal panes parked in the pool (their
// sockets keep receiving output); only this workspace's DOM is rebuilt.
function clearWorkspaceView() {
  if (typeof renaming !== 'undefined') renaming = null;
  if (typeof clearRenameLatest === 'function') clearRenameLatest();
  if (typeof pendingSplits !== 'undefined') pendingSplits.clear();
  for (const p of panes.values()) { if (isFloating(p)) continue; if (p.key.startsWith('terminal:')) { p._observedOnce = false; p.chat?.parkScrollState?.(); p.el.remove(); p.dropWebgl?.(); } else p.dispose(); }
  for (const pending of pendingNewTabs.values()) { pending.el?.querySelector?.('.start-box')?._dispose?.(); pending.el.remove(); }
  pendingNewTab?.el?.querySelector?.('.start-box')?._dispose?.();
  pendingNewTabs.clear();
  pendingNewTab = null;
  for (const s of spaces.values()) { s.el.querySelector?.('.start-box')?._dispose?.(); s.el.remove(); }
  panes.clear(); spaces.clear(); termCtx.clear();
  if (typeof syncRemotePoller === 'function') syncRemotePoller();
}

// The page is leaving a host (or the host was removed): tear its view down the
// way a same-host workspace switch does, while it is still the active host so
// every message about it still names it. Terminal panes park in the pool (their
// sockets keep the output); other panes — the browser's native views — dispose.
export function retireHost(hostID) {
  if (typeof usagePane !== 'undefined' && usagePane && sameHostID(usagePane.hostID, hostID) && !isFloating(usagePane)) closeUsagePopover();
  const own = panes.bound(hostID);
  for (const p of [...own.values()]) { if (isFloating(p)) continue; if (p.key.startsWith('terminal:')) { p._observedOnce = false; p.chat?.parkScrollState?.(); p.el.remove(); p.dropWebgl?.(); } else p.dispose(); }
  if (typeof pendingNewTabs !== 'undefined') {
    const ownNewTabs = typeof pendingNewTabs.bound === 'function' ? pendingNewTabs.bound(hostID) : pendingNewTabs;
    for (const pending of ownNewTabs.values()) { pending.el?.querySelector?.('.start-box')?._dispose?.(); pending.el.remove(); }
    ownNewTabs.clear();
  }
  if (typeof pendingNewTab !== 'undefined' && pendingNewTab && (pendingNewTab.hostID === hostID || hostID === activeHostID())) {
    pendingNewTab.el?.querySelector?.('.start-box')?._dispose?.();
    pendingNewTab = null;
  }
  if (typeof pendingSplits !== 'undefined') {
    const ownSplits = typeof pendingSplits.bound === 'function' ? pendingSplits.bound(hostID) : pendingSplits;
    ownSplits.clear();
  }
  for (const s of [...spaces.bound(hostID).values()]) { s.el.querySelector?.('.start-box')?._dispose?.(); s.el.remove(); }
  own.clear();
  spaces.bound(hostID).clear();
  termCtx.bound(hostID).clear();
  if (typeof renaming !== 'undefined' && renaming && (sameHostID(renaming.pane?.hostID, hostID) || sameHostID(hostID, activeHostID()))) renaming = null;
  if (typeof clearRenameLatest === 'function' && sameHostID(hostID, activeHostID())) clearRenameLatest();
  if (typeof syncRemotePoller === 'function') syncRemotePoller();
}

// A host left the page's host list for good: its parked terminals are gone too
// (their sockets would otherwise sit in the pool for a host nobody can reach).
export function closeHost(hostID) {
  const prefix = hostID + '\u0000';
  for (const [key, p] of pool.panes) {
    if (key.startsWith(prefix) && p?.chat) p.chat.dropDraft = true;
  }
  for (const p of panes.bound(hostID).values()) {
    if (p?.chat) p.chat.dropDraft = true;
  }
  if (floating?.pane && sameHostID(floating.pane.hostID, hostID) && floating.pane.chat) {
    floating.pane.chat.dropDraft = true;
  }
  if (floating?.state && sameHostID(floating.state.hostID, hostID)) floating.close({ focus: false });
  retireHost(hostID);
  recentTerms.bound(hostID).clear();
  for (const key of [...pool.panes.keys()]) {
    if (!key.startsWith(prefix)) continue;
    const p = pool.panes.get(key);
    if (p) p.dispose({ closed: true, dropDraft: true });
    else pool.delete(key);
  }
}

function renderWorkspaceNotice() {
  if (!bodyEl) return;
  if (workspaceState === 'ready') {
    noticeEl?.remove();
    noticeEl = null;
    return;
  }
  const retry = workspaceIssue?.retry;
  const pair = workspaceIssue?.pair;
  const title = workspaceState === 'loading' ? '正在读取终端…'
    : workspaceState === 'unknown' ? '终端状态未知' : '无法读取终端列表';
  const text = workspaceIssue?.message
    || '正在向远程确认终端列表。终端不会因为这个页面关闭或连接断开而结束。';
  noticeEl ||= h('div.ws-notice');
  noticeEl.setAttribute('aria-live', 'polite');
  noticeEl.replaceChildren(h('div.ctx-empty.ws-state',
    h('div',
      h('h3', title),
      h('p', text),
      (pair || retry) ? h('div.row',
        pair ? h('button.btn.primary', { type: 'button', onclick: () => pair() }, icon('server'), '重新配对') : null,
        // Retry alone keeps the primary style it always had for the page host;
        // next to 「重新配对」 it is the secondary action.
        retry ? h('button.btn' + (pair ? '' : '.primary'), { type: 'button', onclick: () => retry() }, icon('refresh'), '重试') : null) : null)));
  if (!noticeEl.isConnected) bodyEl.append(noticeEl);
}
// A workspace shown from `visited` is still being confirmed: callers that
// wait for the list (a second switch, retry) see 'loading' until it lands.
export const workspaceStatus = () => (settling ? 'loading' : workspaceState);
export const workspaceSettling = () => settling;

// The page leaves workspace `id` (any switch). Remember what it showed; a
// failed or unread list leaves nothing to come back to.
export function leaveWorkspace(id) {
  settling = false;
  if (!id) return;
  if (workspaceState === 'ready') visited.set(id, [...app.terms.values()]);
  else visited.delete(id);
}
// N4 (D62): draw a visited workspace from its live pool panes, with no round
// trip and no loading text. Called after app.wsId/app.ui switched to `id`;
// false keeps the loading state (revisit-model.js says when).
// The pool keys a pane by its host (poolKey(id, hostID)); the model's live(id)
// callback only gets the bare terminal id, so resolve the host from the info
// rows the decision runs over (withHost stamped them), defaulting to the
// active host. No bare-id fallback: a pane of another host must not match.
// A released pane (LRU dropped its xterm/socket) still counts as present: it
// keeps its slot and revives on demand instead of forcing the loading state.
const hostOfIdFor = (infos) => new Map(infos.map((t) => [t.id, t.hostID || activeHostID()]));
const presentFor = (infos) => {
  const hostOfId = hostOfIdFor(infos);
  return (id) => !!pool.get(poolKey(id, hostOfId.get(id) || activeHostID()));
};
const liveFor = (infos) => {
  const hostOfId = hostOfIdFor(infos);
  return (id) => { const p = pool.get(poolKey(id, hostOfId.get(id) || activeHostID())); return !!p && !p.released; };
};
const pooledInfo = (t) => pool.get(poolKey(t.id, t.hostID || activeHostID()))?.info || null;
export function showVisited(id) {
  const cached = visited.get(id);
  const list = revisitList({ cached, contexts: app.ui.contexts, present: presentFor(cached || []) });
  const infos = list && list.map(pooledInfo).filter(Boolean);
  if (!list || !infos.length || !showWorkspace(infos, { sweepStale: false })) return false;
  settling = true;
  settlingIds = new Set(list.map((t) => t.id));
  return true;
}

// N5: draw a workspace from the list its hover prefetch read (≤ TTL_MS old)
// and correct in place when the switch's own read answers, as a revisit does.
// The visible panes connect now and take the prefetched io streams.
export function showPrefetched(list, { save = true, prune = true } = {}) {
  if (!showWorkspace(list, { save, prune, sweepStale: false })) return false;
  settling = true;
  settlingIds = new Set(list.map((t) => t.id));
  return true;
}
// N5: a terminal that already has a pane keeps its own stream.
export const hasPane = (id, hostID = activeHostID()) => { const p = pool.get(poolKey(id, hostID)); return !!p && !p.released && !!p.sock; };
// FT63-01: the current workspace reads its list again (the event streams came
// back, 「重新连接」, a restore). Drawn and with every pane live, it stays on
// screen and the answer corrects it in place, as a revisit does; false keeps
// the loading state (first read, last read failed, a pane was released).
export function holdWorkspace() {
  const terms = [...app.terms.values()];
  const list = holdList({ ready: workspaceState === 'ready', terms, live: liveFor(terms) });
  if (!list) return false;
  settling = true;
  settlingIds = new Set(list.map((t) => t.id));
  return true;
}

// A failed read is shown as an unknown state, never as an empty workspace:
// saved tabs and splits stay untouched until an authoritative list arrives.
export function beginWorkspace({ state = 'loading', message = '', retry = null, pair = null } = {}) {
  carryFloatingLayout();
  settling = false;
  workspaceState = state;
  workspaceIssue = { message, retry, pair };
  if (typeof app !== 'undefined' && app) app.terms = typeof HostScopedMap === 'function' ? new HostScopedMap() : new Map();
  clearWorkspaceView();
  emptyCtxEl?.remove(); emptyCtxEl = null;
  if (tabsEl) tabsEl.textContent = '';
  renderWorkspaceNotice();
}

// Called only with a successful, well-formed terminal list for app.wsId.
export function showWorkspace(list, { save = true, prune = true, sweepStale = true, startedAt } = {}) {
  const valid = validTerminalList(list, app.wsId);
  if (!valid) return false;
  carryFloatingLayout();
  if (settling) return settleWorkspace(valid, { save, prune, startedAt });
  clearWorkspaceView();
  workspaceState = 'ready';
  workspaceIssue = null;
  renderWorkspaceNotice();
  const hostID = activeHostID();
  const stamped = valid.map((t) => withHost(t, hostID));
  app.terms = new HostScopedMap(undefined, stamped.map((t) => [t.id, t]));
  reconcile(stamped, { prune });
  const observations = { runs: [], dirtyTabs: false, dirtyBroadcastTabs: null, dirtyDedupeTabs: null, changed: false, save, startedAt };
  for (const t of stamped) {
    const old = pool.get(poolKey(t.id, hostID));
    if (old) {
      panes.set(old.key, old);
      old.observeTerminal(t, observations);
      continue;
    }
    if (save && typeof AgentChat === 'function') {
      const engine = t.agent?.engine || t.unmanaged?.engine;
      if (t.alive !== false && engine !== 'claude' && engine !== 'codex') AgentChat.clearStoredPreference?.(t);
    }
    panes.set(termKey(t.id), PANE_TYPES.get('terminal').create({ k: 'terminal', id: t.id }, undefined, { lazy: true, deferPump: true }));
  }
  for (const observed of observations.runs) observed();
  if (observations.dirtyDedupeTabs) for (const tab of observations.dirtyDedupeTabs) dedupeHeads(tab);
  // Membership can change even when every surviving pane's metadata is equal.
  for (const c of Object.values(app.ui.contexts)) for (const tab of c.tabs) {
    applyBroadcast(tab);
    reconcileBroadcast(tab);
  }
  if (observations.dirtyTabs) renderTabs();
  if (observations.changed) bus.emit('terminals-changed');
  const eqHost = typeof sameHostID === 'function' ? sameHostID : (a, b) => a === b;
  for (const id of [...pool.panes.keys()]) {
    const p = pool.get(id);
    const floatingPane = typeof isFloating === 'function' && isFloating(p);
    const staleInWs = prune && sweepStale && !!app.wsId && eqHost(p.hostID || hostID, hostID) && p.ws === app.wsId;
    if ((p.released || p.gone || staleInWs) && panes.bound(p.hostID).get(p.key) !== p && !floatingPane) {
      p.dispose({ closed: !!(p.gone || staleInWs) });
    }
  }
  for (const [ctx, c] of Object.entries(app.ui.contexts)) for (const tab of c.tabs) for (const leaf of leaves(tab.tree)) {
    if (leaf.k === 'terminal' || panes.has(paneKey(leaf))) continue;
    const p = PANE_TYPES.get(leaf.k)?.create(leaf, ctx);
    if (p) panes.set(p.key, p); else if (prune) tab.tree = removeLeaf(tab.tree, paneKey(leaf));
  }
  tidyTabs();
  if (save) saveUiNow();
  if (typeof syncRemotePoller === 'function') syncRemotePoller();
  // The visible tab's streams start before anything else the switch opens
  // (watchers, editor, agents): the browser performs WebSocket handshakes to
  // one host in the order they were created, so a visible terminal queued
  // behind them waits for each. The next tab's terminal goes right behind it;
  // the rest follows from the background queue.
  connectShown();
  connectNext();
  bgPump();
  return true;
}
function tidyTabs() {
  for (const c of Object.values(app.ui.contexts)) {
    c.tabs = c.tabs.filter((tab) => tab.tree);
    for (const tab of c.tabs) if (!leafKeys(tab.tree).includes(tab.focus)) tab.focus = leafKeys(tab.tree)[0];
    if (!c.tabs.some((tab) => tab.id === c.active)) c.active = c.tabs[0]?.id || null;
  }
}
// Run one authoritative reconcile + persist once live workspace metadata lands
// after a provisional warm-boot snapshot hydration.
export function reconcileWorkspace() {
  if (workspaceState !== 'ready' || settling) return false;
  settling = true;
  settlingIds = new Set(app.terms.keys());
  return settleWorkspace([...app.terms.values()], { save: true, prune: true });
}
// N4: the list for a workspace shown from `visited` arrived. Correct it in
// place: new terminals are added, gone ones taken away, and only the tabs
// whose split tree changed are redrawn. Panes that stay keep their element,
// so nothing flashes and the keyboard stays where it was.
function settleWorkspace(list, { save = true, prune = true, startedAt } = {}) {
  settling = false;
  // The panes were usable before the list landed. A terminal opened here in
  // the meantime may be missing from it, and one closed here may still be in
  // it; what the page did itself since then stands.
  const listed = new Set(list.map((t) => t.id));
  const valid = [
    ...list.filter((t) => !settlingIds.has(t.id) || app.terms.has(t.id)),
    ...[...app.terms.values()].filter((t) => !settlingIds.has(t.id) && !listed.has(t.id)),
  ];
  const sig = (tab) => JSON.stringify([tab.tree, tab.focus]);
  const before = new Map(Object.entries(app.ui.contexts).map(([k, c]) => [k, { active: c.active, tabs: new Map(c.tabs.map((t) => [t.id, sig(t)])) }]));
  const ids = new Set(valid.map((t) => t.id));
  // Terminal panes the authoritative list confirmed left this host's view.
  // They are dropped from the view map here and reclaimed from the pool below
  // regardless of their released flag (a revived zombie has released=false).
  const removedPanes = [];
  for (const p of [...panes.values()]) {
    if (p.kind === 'terminal' && !ids.has(p.id)) {
      removedPanes.push(p);
      p.el.remove(); panes.delete(p.key); termCtx.delete(p.id);
    }
  }
  const hostID = activeHostID();
  const stamped = valid.map((t) => withHost(t, hostID));
  app.terms = new HostScopedMap(undefined, stamped.map((t) => [t.id, t]));
  reconcile(stamped, { prune });
  const observations = { runs: [], dirtyTabs: false, dirtyBroadcastTabs: null, dirtyDedupeTabs: null, changed: false, save, startedAt };
  for (const t of stamped) {
    const old = pool.get(poolKey(t.id, t.hostID || hostID));
    if (old) {
      panes.set(old.key, old);
      old.observeTerminal(t, observations);
      continue;
    }
    if (save && typeof AgentChat === 'function') {
      const engine = t.agent?.engine || t.unmanaged?.engine;
      if (t.alive !== false && engine !== 'claude' && engine !== 'codex') AgentChat.clearStoredPreference?.(t);
    }
    panes.set(termKey(t.id), PANE_TYPES.get('terminal').create({ k: 'terminal', id: t.id }, undefined, { lazy: true, deferPump: true }));
  }
  for (const observed of observations.runs) observed();
  if (observations.dirtyDedupeTabs) for (const tab of observations.dirtyDedupeTabs) dedupeHeads(tab);
  // Reclaim every terminal the authoritative list confirmed gone from this
  // host's view, not just still-released ones. A visible first frame runs
  // ensureOpen -> revive, which flips released back to false before the 4004
  // gone and the list answer arrive; gating only on released would leave that
  // revived zombie pooled and remountable on the next revisit. The view loop
  // above already scoped these to the current host/workspace, so terminals
  // opened during the read (in ids) and other hosts' parked panes are safe.
  for (const p of removedPanes) {
    if (pool.get(poolKey(p.id, p.hostID)) === p) p.dispose({ closed: true });
  }
  // Pool-only released or deleted panes never mounted a view this settle (LRU
  // evicted or omitted from showVisited/showPrefetched, no socket to learn the
  // delete off-screen). Symmetric with showWorkspace's sweep; the removedPanes
  // pass above already covered any that were mounted.
  const eqHost = typeof sameHostID === 'function' ? sameHostID : (a, b) => a === b;
  for (const id of [...pool.panes.keys()]) {
    const p = pool.get(id);
    const floatingPane = typeof isFloating === 'function' && isFloating(p);
    const staleInWs = prune && !!app.wsId && eqHost(p.hostID || hostID, hostID) && p.ws === app.wsId;
    if ((p.released || p.gone || staleInWs) && panes.bound(p.hostID).get(p.key) !== p && !floatingPane) {
      p.dispose({ closed: !!(p.gone || staleInWs) });
    }
  }
  for (const c of Object.values(app.ui.contexts)) for (const tab of c.tabs) {
    applyBroadcast(tab);
    reconcileBroadcast(tab);
  }
  const liveNonTermKeys = new Set();
  for (const [ctx, c] of Object.entries(app.ui.contexts)) for (const tab of c.tabs) for (const leaf of leaves(tab.tree)) {
    if (leaf.k === 'terminal') continue;
    const key = paneKey(leaf);
    if (panes.has(key)) { liveNonTermKeys.add(key); continue; }
    const p = PANE_TYPES.get(leaf.k)?.create(leaf, ctx);
    if (p) { panes.set(p.key, p); liveNonTermKeys.add(p.key); }
    else if (prune) tab.tree = removeLeaf(tab.tree, key);
  }
  const staleNonTerms = [];
  for (const [key, p] of [...panes.entries()]) {
    if (p.kind !== 'terminal' && !liveNonTermKeys.has(key)) {
      panes.delete(key);
      staleNonTerms.push(p);
    }
  }
  tidyTabs();
  const owner = document.activeElement;
  const ownerInArea = !!owner && !!bodyEl?.contains(owner);
  for (const p of staleNonTerms) {
    p.el?.remove?.();
    p.dispose?.();
  }
  let changed = observations.changed || before.size !== Object.keys(app.ui.contexts).length;
  for (const [ctx, c] of Object.entries(app.ui.contexts)) {
    const was = before.get(ctx);
    const s = spaces.get(ctx);
    // A layout changed before the list was asked for (restore.js puts restored
    // terminals into their saved tabs) is already in `before`; what is drawn
    // decides for those tabs.
    const drawn = (tab) => {
      if (!s) return true;
      const el = s.tabEls.get(tab.id);
      return !!el && leafKeys(tab.tree).every((k) => {
        const p = panes.get(k);
        return isFloating(p) || el.contains(p?.el || null);
      });
    };
    const hideAll = typeof pendingNewTab !== 'undefined' && !!(pendingNewTab?.selected && pendingNewTab.ctx === ctx);
    const revealed = (tab) => tab.id === c.active && !hideAll && (was?.active !== c.active || !!s?.tabEls.get(tab.id)?.hidden);
    const redraw = c.tabs.filter((tab) => was?.tabs.get(tab.id) !== sig(tab) || !drawn(tab) || revealed(tab));
    const redrawSet = new Set(redraw);
    if (s) {
      for (const tab of c.tabs) {
        if (redrawSet.has(tab)) continue;
        const el = s.tabEls.get(tab.id);
        if (!el) continue;
        el._tab = tab;
        if (el._treeRoot && !tab.tree?.k && typeof syncMountedSplit === 'function' && !syncMountedSplit(tab, tab.tree, el._treeRoot)) {
          redraw.push(tab);
          redrawSet.add(tab);
        }
      }
    }
    const dropped = [];
    if ((was && was.tabs.size) || s?.tabEls?.size) {
      const liveTabIds = new Set(c.tabs.map((tab) => tab.id));
      const seen = new Set();
      if (was) for (const id of was.tabs.keys()) if (!liveTabIds.has(id) && !seen.has(id)) { seen.add(id); dropped.push(id); }
      if (s?.tabEls) for (const id of s.tabEls.keys()) if (!liveTabIds.has(id) && !seen.has(id)) { seen.add(id); dropped.push(id); }
    }
    if (!redraw.length && !dropped.length && was?.active === c.active) continue;
    changed = true;
    if (!s) continue; // never drawn: showContext builds it from the layout
    for (const id of dropped) { s.tabEls.get(id)?.remove(); s.tabEls.delete(id); }
    for (const tab of redraw) renderTab(ctx, tab, false);
    if (redraw.length) syncPaneCloseButtons(s.tabEls.values());
    else if (dropped.length) syncTermBodyRail(bodyEl);
    for (const [id, el] of s.tabEls) {
      const hidden = hideAll || id !== c.active;
      if (el.hidden !== hidden) {
        el.hidden = hidden;
        if (!hidden && typeof cur === 'function' && ctx === cur() && el._tab?.tree && typeof panes !== 'undefined' && typeof leafKeys === 'function') {
          const zk = typeof zoomKey === 'function' ? zoomKey(el._tab) : null;
          for (const k of leafKeys(el._tab.tree)) {
            if (zk && k !== zk) continue;
            const p = panes.get(k);
            if (p && (typeof isFloating !== 'function' || !isFloating(p))) {
              if (p._updateDirty) { p._updateDirty = false; p.update?.(); }
              if (p.chat && !p.chat.disposed) p.chat.onReveal?.();
            }
          }
          refitRevealedTab(ctx, el._tab, el);
        }
      }
    }
    renderEmpty(ctx);
  }
  renderTabs();
  // A redrawn tab re-parents its panes, which drops focus to <body>. Give it
  // back to the element that had it; anything that took focus since keeps it.
  // When that element left the screen (its tab was closed or another became
  // active), the keyboard goes to the shown tab's pane.
  const active = document.activeElement;
  if (owner && (!active || active === document.body || active === owner)) {
    if (owner.isConnected && owner.getClientRects().length) { if (owner !== active) owner.focus({ preventScroll: true }); }
    else if (ownerInArea) focusActive();
  }
  if (save) saveUiNow();
  if (typeof syncRemotePoller === 'function') syncRemotePoller();
  connectShown();
  connectNext();
  bgPump();
  if (changed) bus.emit('terminals-changed');
  return true;
}
// Put every terminal in its context's tabs; keep saved layouts for the rest.
function reconcile(list) {
  const prune = arguments[1]?.prune !== false;
  bus.emit('terminal-layout-reconcile', { phase: 'before', hostID: app.hostId, wsID: app.wsId });
  const ws = app.ws;
  // When workspace metadata is provisional (warm-boot snapshot before live
  // /api/workspaces), keep each terminal's declared/saved context intact and
  // defer destructive pruning until live workspace metadata arrives.
  const savedCtxOf = !prune ? new Map() : null;
  if (savedCtxOf) {
    for (const [key, c] of Object.entries(app.ui.contexts)) {
      for (const tab of Array.isArray(c?.tabs) ? c.tabs : []) {
        const tree = migrate(tab.tree);
        if (!tree) continue;
        for (const k of leafKeys(tree)) {
          if (k.startsWith('terminal:')) savedCtxOf.set(k.slice('terminal:'.length), key);
        }
      }
    }
  }
  for (const t of list) {
    let c = t.context && contextExists(ws, t.context) ? t.context : null;
    if (!c && !prune) c = t.context || savedCtxOf.get(t.id) || null;
    if (!c) c = contextOf(ws, t.cwd) || app.ui.ctx;
    if (c) termCtx.set(t.id, c);
  }
  const live = new Set(list.map((t) => termKey(t.id)));
  const ctxKeys = new Map();
  const ctxLaunches = new Map();
  let captured = false;
  for (const [key, c] of Object.entries(app.ui.contexts)) {
    c.tabs = (Array.isArray(c.tabs) ? c.tabs : []).map((tab) => ({ ...tab, tree: migrate(tab.tree) })).filter((tab) => tab.tree);
    for (const tab of c.tabs) for (const k of leafKeys(tab.tree)) {
      const id = k.slice(k.indexOf(':') + 1);
      // Only terminal leaves are reconciled. Registered non-terminal panes
      // (browser, team, history, …) stay in the layout and are recreated by
      // PANE_TYPES below, so this read cannot clear another feature's pane.
      if (prune && k.startsWith('terminal:') && (!live.has(k) || termCtx.get(id) !== key)) {
        if (!captured) { bus.emit('terminal-layout-prune'); captured = true; }
        tab.tree = removeLeaf(tab.tree, k);
      }
    }
    c.tabs = c.tabs.filter((tab) => tab.tree);
    const keys = new Set();
    let launches = null;
    for (const tab of c.tabs) {
      const tabKeys = leafKeys(tab.tree);
      if (!tabKeys.includes(tab.focus)) tab.focus = tabKeys[0];
      for (const k of tabKeys) {
        keys.add(k);
        if (k.startsWith('launch:')) {
          if (!launches) { launches = new Map(); ctxLaunches.set(key, launches); }
          if (!launches.has(k)) launches.set(k, tab);
        }
      }
    }
    ctxKeys.set(key, keys);
    if (!c.tabs.some((tab) => tab.id === c.active)) c.active = c.tabs[0]?.id || null;
  }
  for (const t of list) {
    const key = termCtx.get(t.id);
    if (!key) continue;
    const c = ctxUi(key);
    let keys = ctxKeys.get(key);
    if (!keys) { keys = new Set(); ctxKeys.set(key, keys); }
    const tk = termKey(t.id);
    // An Agent started from a pending launch (FT72-02) takes its
    // placeholder's slot, also after a reload.
    if (!keys.has(tk)) {
      const launches = t.launch ? ctxLaunches.get(key) : null;
      const launchKey = launches ? 'launch:' + t.launch : '';
      const tab = launchKey ? launches.get(launchKey) : null;
      if (tab) {
        tab.tree = replaceLeaf(tab.tree, launchKey, { k: 'terminal', id: t.id });
        if (tab.focus === launchKey) tab.focus = tk;
        launches.delete(launchKey);
        keys.delete(launchKey);
      } else {
        c.tabs.push({ id: 'tab-' + t.id, tree: { k: 'terminal', id: t.id }, focus: tk });
      }
      keys.add(tk);
    }
    if (!c.active) c.active = c.tabs[0].id;
  }
  // The layout may have dropped a whole tab (its terminals are gone). A
  // broadcast switch on that tab can no longer be shown, so close it once.
  pruneMissingBroadcasts();
  bus.emit('terminal-layout-reconcile', { phase: 'after', hostID: app.hostId, wsID: app.wsId });
}
// Replace the placeholder leaf of launch `id` in context layout c by terminal
// `term`; false when this layout has no such placeholder.
function swapLaunchLeaf(c, id, term) {
  const key = 'launch:' + id;
  const tab = c.tabs.find((x) => leafKeys(x.tree).includes(key));
  if (!tab) return false;
  tab.tree = replaceLeaf(tab.tree, key, { k: 'terminal', id: term });
  if (tab.focus === key) tab.focus = termKey(term);
  return true;
}
// FT72-01: the Agent of a pending launch started. Its terminal replaces the
// placeholder in place (same tab, same split slot); the keyboard moves with
// it only when it was on the placeholder.
export function launchStarted(id, info) {
  const key = 'launch:' + id;
  const old = panes.get(key);
  if (!old || panes.has(termKey(info.id))) return false;
  const ctx = old.ctx;
  const c = ctxUi(ctx);
  const tab = tabOf(ctx, key);
  if (!tab) return false;
  const hadFocus = !!old.el?.contains(document.activeElement);
  app.terms.set(info.id, info);
  termCtx.set(info.id, ctx);
  const p = PANE_TYPES.get('terminal').create({ k: 'terminal', id: info.id });
  panes.set(p.key, p);
  swapLaunchLeaf(c, id, info.id);
  old.dispose();
  panes.delete(key);
  const s = spaces.get(ctx);
  if (s) s.order = s.order.map((x) => (x === key ? p.key : x));
  saveUiNow();
  renderContext(ctx);
  if (hadFocus && ctx === cur() && T()?.active === tab.id) focusNextFrame(() => p.focus(), { valid: () => !!p.el?.isConnected && T()?.active === tab.id });
  bus.emit('agents-changed');
  bus.emit('terminals-changed');
  return true;
}
// The pending launch is gone (cancelled here or elsewhere): drop its
// placeholder without asking.
export function dropLaunch(id) {
  const key = 'launch:' + id;
  const p = panes.get(key);
  if (p) { p.gone = true; dropClosedPane(p, key); return true; }
  // Not shown yet (layout only): forget the leaf.
  for (const c of Object.values(app.ui.contexts || {})) for (const tab of c.tabs || []) {
    if (!leafKeys(tab.tree).includes(key)) continue;
    tab.tree = removeLeaf(tab.tree, key);
    if (tab.focus === key) tab.focus = leafKeys(tab.tree)[0];
  }
  return false;
}
export function showContext(ctx) {
  if (!ctx) {
    if (typeof renaming !== 'undefined') renaming = null;
    if (typeof clearRenameLatest === 'function') clearRenameLatest();
  }
  if (workspaceState !== 'ready') {
    if (typeof renaming !== 'undefined') renaming = null;
    if (typeof clearRenameLatest === 'function') clearRenameLatest();
    for (const s of spaces.values()) { s.el.querySelector?.('.start-box')?._dispose?.(); s.el.hidden = true; }
    if (tabsEl) tabsEl.textContent = '';
    renderWorkspaceNotice();
    return;
  }
  const state = ctx ? ctxUi(ctx) : null, tab = state?.tabs.find(t => t.id === state.active);
  const existingSpace = spaces.get(ctx);
  const wasSpaceHidden = existingSpace?.el.hidden !== false;
  const tabAlreadyUnhidden = !!(tab && existingSpace?.tabEls.get(tab.id) && !existingSpace.tabEls.get(tab.id).hidden);
  if (tab && wasSpaceHidden) noteTabSwitch(tab, 'request');
  for (const [k, s] of spaces) {
    if (k !== ctx && !s.el.hidden && typeof panes !== 'undefined' && typeof leafKeys === 'function') {
      for (const el of s.tabEls.values()) {
        if (el.hidden || !el._tab?.tree) continue;
        for (const pk of leafKeys(el._tab.tree)) {
          const p = panes.get(pk);
          p?.deactivate?.();
          if (p?.chat && !p.chat.disposed && (typeof isFloating !== 'function' || !isFloating(p))) p.chat.parkScrollState?.();
        }
      }
    }
    if (k !== ctx && !s.el.hidden) s.el.querySelector?.('.start-box')?._dispose?.();
    s.el.hidden = k !== ctx;
  }
  if (!ctx) { if (tabsEl) tabsEl.textContent = ''; renderNoDirectory(); return; }
  emptyCtxEl?.remove();
  space(ctx).el.hidden = false;
  if (tab) noteTabSwitch(tab, 'reveal');
  renderContext(ctx);
  if (wasSpaceHidden && tabAlreadyUnhidden && space(ctx).tabEls.get(tab.id)?.hidden === false && typeof panes !== 'undefined' && typeof leafKeys === 'function' && tab.tree) {
    const zk = typeof zoomKey === 'function' ? zoomKey(tab) : null;
    for (const k of leafKeys(tab.tree)) {
      if (zk && k !== zk) continue;
      const p = panes.get(k);
      if (p && (typeof isFloating !== 'function' || !isFloating(p))) {
        if (p._updateDirty) { p._updateDirty = false; p.update?.(); }
        if (p.chat && !p.chat.disposed) p.chat.onReveal?.();
      }
    }
  }
}

// Only reachable when a Project has no usable directory at all. It is not an
// empty-focus state: an unfocused workspace still opens its Project default.
let emptyCtxEl = null;
function renderNoDirectory() {
  noticeEl?.remove(); noticeEl = null;
  if (!bodyEl) return;
  if (!app.ws) { // no Project yet: nothing here can work except creating one
    emptyCtxEl?.remove(); emptyCtxEl = h('div.ctx-empty.no-directory', { dataset: { noProject: '1' } }, noProjectState());
    bodyEl.append(emptyCtxEl);
    return;
  }
  if (emptyCtxEl?.dataset.noProject) { emptyCtxEl.remove(); emptyCtxEl = null; }
  emptyCtxEl ||= h('div.ctx-empty.no-directory', h('div',
    h('h3', '这个工作区没有可用目录'),
    h('p', '项目的共享目录和已有会话都还在；添加一个目录后即可新建终端或 Agent。'),
    h('div.row', h('button.btn.primary', { type: 'button', onclick: () => bus.emit('choose-focus', app.wsId) }, icon('folderPlus'), '添加仓库…'))));
  if (!emptyCtxEl.isConnected) bodyEl.append(emptyCtxEl);
}
// terminals in a context (most recently focused first) for linkage targets
export function contextTerminals(ctx) {
  const s = spaces.get(ctx);
  const inCtx = [...panes.values()].filter((p) => p.kind === 'terminal' && p.ctx === ctx);
  const order = [...(s?.order || []).map((k) => panes.get(k)).filter((p) => p && p.ctx === ctx)];
  const c = ctxUi(ctx);
  const vis = c?.tabs.find((t) => t.id === c.active);
  const visible = vis && panes.get(vis.focus);
  if (visible && !order.includes(visible)) order.push(visible); // never focused yet: the visible one
  for (const p of inCtx) if (!order.includes(p)) order.push(p);
  return order.filter((p) => p.kind === 'terminal').map((p) => ({ id: p.id, agent: p.isAgentPane, alive: p.info.alive, cwd: p.info.cwdNow || p.info.cwd, bracketedMode: p.bracketedMode }));
}
export const targetTerminal = (ctx) => pickTarget(contextTerminals(ctx));

// Manually started agent CLIs of this workspace, merged by terminal id with the
// managed cards so the same terminal is never counted twice. ctx filters to
// one context for the sidebar/tab surfaces; without it the whole workspace is
// returned for the status bar. Shape (also documented for the sidebar):
// {terminal, ws, context, cwd, engine, process, title, session, usage, state}.
export function unmanagedAgents(ctx = null) {
  const list = manualAgentsOf(app.terms, app.agents.values(), app.wsId);
  if (!ctx) return list;
  return list.filter((a) => (a.context || termCtx.get(a.terminal) || contextOf(app.ws, a.cwd)) === ctx);
}

const visibleCache = {
  hostID: null,
  ctxId: null,
  tabsRef: null,
  tabIdx: -1,
  tabRef: null,
  treeRef: null,
  zoomSaved: undefined,
  floatPane: null,
  keys: new Set(),
};
export function refreshAgentState() {
  const hasVis = typeof visiblePane === 'function' && typeof cur === 'function';
  const fltRef = typeof floating !== 'undefined' ? floating : null;
  const dedupeTabs = new Set();
  const list = typeof viewPanes === 'function' ? viewPanes() : [...panes.values(), ...(fltRef?.pane ? [fltRef.pane] : [])];
  for (const p of new Set(list)) {
    if (!p.update) continue;
    const floatOwned = typeof isFloating === 'function' ? isFloating(p) : !!fltRef?.owns?.(p);
    const vis = floatOwned ? !!fltRef?.visible?.(p) : (!hasVis || visiblePane(p.key));
    if (vis) {
      p._updateDirty = false;
      p.update({ dedupe: false });
      const view = p.el?.closest?.('.term-tabview');
      if (view?._tab) dedupeTabs.add(view._tab);
    } else {
      p._updateDirty = true;
    }
  }
  if (typeof dedupeHeads === 'function') for (const tab of dedupeTabs) dedupeHeads(tab);
  renderTabs();
  // the focused agent terminal is being looked at: its new output is seen
  const focusedNow = typeof document !== 'undefined' && !document.hidden
    && (typeof document.hasFocus !== 'function' || document.hasFocus() || (typeof nativeWindowKey !== 'undefined' && nativeWindowKey === true));
  if (!focusedNow) return;
  const occludedNow = typeof centerOccluded === 'function' ? centerOccluded() : (() => {
    if (typeof document === 'undefined') return false;
    const m = document.getElementById?.('main'), o = document.getElementById?.('overview');
    if (o && o === m) return false;
    return !!m?.classList?.contains?.('settings-active') || !!(o && !o.hidden);
  })();
  const paneIsFloat = (pane) => !!pane && (
    pane === fltRef?.pane
    || (typeof isFloating === 'function' && isFloating(pane))
    || (!!fltRef && !!fltRef.owns?.(pane))
    || pane.floating === true
  );
  const paneFloatVisible = (pane) => paneIsFloat(pane) && (fltRef && typeof fltRef.visible === 'function' ? !!fltRef.visible(pane) : true);
  const activeFor = (pane) => typeof windowActive === 'function'
    ? windowActive(pane)
    : (paneIsFloat(pane) ? paneFloatVisible(pane) : !occludedNow);
  const a = document.activeElement?.closest?.('.pane')?.dataset.pane;
  const fp = a && ((fltRef?.hasFocus?.() && fltRef.pane?.key === a) ? fltRef.pane : panes.get(a));
  if (fp?.unread?.() && activeFor(fp)) markSeen(fp);
  const tab = typeof activeTab === 'function' ? activeTab() : null;
  const ap = tab && panes.get(tab.focus || leafKeys(tab.tree)[0]);
  const floatingFocused = !!fltRef?.hasFocus?.();
  // In a split tab, another focused pane must not clear this one; the same
  // goes for a focused floating pane. Only loose focus (e.g. body) or this
  // pane owning focus may auto-mark the active tab's docked pane.
  if (ap && ap !== fp && !fp && !floatingFocused && !paneIsFloat(ap) && ap.chat?.active && (!hasVis || visiblePane(ap.key)) && ap.unread?.() && activeFor(ap)) markSeen(ap);
  const flt = fltRef?.pane;
  // A floating pane is auto-marked only when it itself owns focus or the user
  // is interacting inside it, never merely because the main window is focused.
  const fltOwnFocus = !!flt && (floatingFocused || !!flt.el?.contains?.(document.activeElement));
  if (flt && flt !== fp && fltOwnFocus && fltRef.visible?.(flt) && flt.unread?.() && activeFor(flt)) markSeen(flt);
}
export function visiblePane(key, targetHostID = activeHostID()) {
  if (document.hidden) return false;
  const hostID = activeHostID();
  const floatPane = floating?.pane || null;
  if (floatPane?.hostID === targetHostID && floatPane.key === key) return floating.visible(floatPane);
  if (targetHostID !== hostID) return false;
  const ctxId = cur();
  if (pendingNewTab?.selected && pendingNewTab.ctx === ctxId) return false;
  const c = ctxId != null ? app.ui?.contexts?.[ctxId] : null;
  const tabs = c?.tabs;
  if (!tabs) { visibleCache.tabRef = null; return false; }
  const activeId = c.active;
  const tabRef = visibleCache.tabRef;
  if (tabRef === null
      || visibleCache.hostID !== hostID
      || visibleCache.ctxId !== ctxId
      || visibleCache.tabsRef !== tabs
      || tabs[visibleCache.tabIdx] !== tabRef
      || tabRef.id !== activeId
      || tabRef.tree !== visibleCache.treeRef
      || zoomed.get(tabRef.id) !== visibleCache.zoomSaved
      || visibleCache.floatPane !== floatPane) {
    const keys = visibleCache.keys;
    keys.clear();
    const idx = activeId != null ? tabs.findIndex((t) => t.id === activeId) : -1;
    const tab = idx >= 0 ? tabs[idx] : null;
    if (!tab) { visibleCache.tabRef = null; return false; }
    const zoom = zoomKey(tab); // panes hidden by a zoom are not on screen
    if (zoom) keys.add(zoom);
    else addTreeKeys(tab.tree, keys);
    visibleCache.hostID = hostID;
    visibleCache.ctxId = ctxId;
    visibleCache.tabsRef = tabs;
    visibleCache.tabIdx = idx;
    visibleCache.tabRef = tab;
    visibleCache.treeRef = tab.tree;
    visibleCache.zoomSaved = zoomed.get(tab.id);
    visibleCache.floatPane = floatPane;
  }
  if (!visibleCache.keys.has(key)) return false;
  const p = panes.get(key);
  return !!p && p.ctx === ctxId;
}
export const contextsWithTerminals = () => new Set([...panes.values()].map((p) => p.ctx).filter(Boolean));

// ---------- create / split / close ----------
function size() {
  const s = spaces.get(cur());
  const p = panes.get(s?.order[0]);
  return p?.opened ? { cols: p.term.cols, rows: p.term.rows } : { cols: 100, rows: 30 };
}
export const defaultSize = size;
function defaultRoot(ctx = cur()) {
  return launchRoot(app.ws, ctx, ctxUi(ctx)?.lastRoot);
}
// focus:false (loomd ui terminal new) adds the tab without switching to it.
// handoff: the open socket of a terminal this page just created (N8).
export function addTab(info, ctx, { focus = true, handoff = null } = {}) {
  info = withHost(info);
  // A terminal that is already shown (a late reply after a page rebuild, A→B→A)
  // is focused, never added twice (BH2-06). The reply is still applied: the
  // terminal belongs to this workspace and the list may not have carried it.
  if (panes.has(termKey(info.id))) {
    handoff?.close(); // the shown pane has its own stream
    if (focus) focusTerminal(info.id);
    return info;
  }
  app.terms.set(info.id, info);
  termCtx.set(info.id, ctx);
  const p = PANE_TYPES.get('terminal').create({ k: 'terminal', id: info.id });
  p.handoff = handoff;
  panes.set(p.key, p);
  const c = ctxUi(ctx);
  const tab = { id: 'tab-' + info.id, tree: { k: 'terminal', id: info.id }, focus: p.key };
  c.tabs.push(tab);
  if (focus || !c.active) c.active = tab.id;
  saveUiNow();
  if (focus && ctx === cur()) {
    renderEmpty(ctx);
    focusTerminal(info.id); // activates and renders the new tab and strip
  } else renderContext(ctx);
  bus.emit('terminals-changed');
  return info;
}
// source: a terminal whose current directory loomd uses instead of cwd when it
// is still inside the workspace (the same rule as a split).
export async function newTerminal(cwd = defaultRoot(), { source } = {}) {
  const ctx = cur();
  const ws = app.wsId;
  if (!ws) return false;
  if (!ctx) { bus.emit('choose-focus', ws); toast('先添加一个仓库目录，再新建终端', 'warn'); return false; }
  if (!cwd) { toast('当前上下文没有目录', 'warn'); return false; }
  const focus = focusRef();
  let restoreFocus = false;
  try {
    const request = apiFor(focus.hostID).createTerminalIO({ ws, cwd, context: ctx, sourceTerminal: source, ...size() });
    // Pending tabs are view-only: they never enter the saved layout, and a
    // workspace rebuild discards them before its authoritative list arrives.
    // The placeholder holds the keyboard: what is typed before the shell
    // exists (Enter and Tab included) is handed to it in order, instead of
    // going to the terminal that had the focus or being dropped.
    const typed = { lines: '' };
    const input = h('textarea.pending-input', { 'aria-label': '正在新建终端，可以先输入', spellcheck: 'false', autocomplete: 'off',
      style: { position: 'absolute', left: '0', top: '0', width: '1px', height: '1px', opacity: '0', border: '0', padding: '0', resize: 'none' },
      onkeydown: (e) => {
        if (e.isComposing || e.metaKey || e.ctrlKey || e.altKey) return;
        const key = { Enter: '\r', Tab: '\t' }[e.key];
        if (!key) return;
        e.preventDefault();
        typed.lines += input.value + key;
        input.value = '';
      } });
    const ownNewTabs = typeof pendingNewTabs.bound === 'function' ? pendingNewTabs.bound(focus.hostID) : pendingNewTabs;
    const pending = { id: 'pending-' + (++pendingNewSerial), hostID: focus.hostID, ctx, cwd, selected: true, input,
      el: h('div.term-tabview', { role: 'tabpanel', tabindex: '-1', 'aria-label': '正在新建终端' },
        h('div.pane.pane-term', { role: 'status', 'aria-label': '正在新建终端' }, h('div.xterm-host'), input)) };
    if (pendingNewTab) pendingNewTab.selected = false;
    pendingNewTab?.drop?.();
    ownNewTabs.set(pending.id, pending);
    pendingNewTab = pending;
    const s = space(ctx);
    s.el.append(pending.el);
    for (const el of s.tabEls.values()) el.hidden = true;
    for (const other of ownNewTabs.values()) if (other !== pending && other.ctx === ctx) other.el.hidden = true;
    if (ctx === cur()) renderTabs();
    input.focus();
    let created;
    let completed = false;
    try { created = await request; completed = true; }
    finally {
      restoreFocus = pending.el.contains(document.activeElement);
      pending.el.remove();
      ownNewTabs.delete(pending.id);
      if (pendingNewTab === pending) {
        pendingNewTab = null;
        if (!completed && stillFocused(focus)) renderContext(ctx);
      } else if (!completed && stillFocused(focus)) renderTabs();
    }
    // Same workspace (including A→B→A): the terminal belongs here; addTab shows
    // it once even if the rebuilt list already carries it. A different
    // workspace drops the reply and the next list read shows the terminal.
    const { info, socket: handoff } = created;
    if (!stillFocused(focus)) { handoff.close(); return false; }
    const added = addTab(info, ctx, { handoff });
    const early = typed.lines + input.value;
    if (early) panes.get(termKey(info.id))?.sendInput(enc.encode(early), true);
    return added;
  } catch (e) {
    if (!stillFocused(focus)) return false;
    if (restoreFocus && ctx === cur()) focusActive();
    toastError('新建终端失败：', e, { context: failureContext({ hostID: focus.hostID, workspace: ws }) });
    return false;
  }
}
// UX-C04: Mod+T opens the new tab where the focused terminal of this context
// is now, like a split. The request names the terminal and loomd reads its
// current directory, so a cd the page has not seen yet still counts and no
// extra round trip is added. Without a focused terminal: the context root.
export function newTerminalFromFocused() {
  const t = T();
  const tab = t?.tabs.find((x) => x.id === t.active);
  const p = tab && panes.get(tab.focus);
  if (p?.kind !== 'terminal' || p.ctx !== cur()) return newTerminal();
  return newTerminal(p.info?.cwd || defaultRoot(), { source: p.id });
}
// ctx: the context the Agent belongs to (default the current one); the new
// task flow names the task it just created.
// WF-01: a new terminal joins tab `tabId` as its rightmost column, every
// column of a flat row equal (a root split gives it 1/(n+1)); the focus stays
// where it is. Without that tab it opens its own, unfocused.
function addTabColumn(info, ctx, tabId) {
  info = withHost(info);
  const tab = ctxUi(ctx).tabs.find((t) => t.id === tabId);
  if (!tab || panes.has(termKey(info.id))) return addTab(info, ctx, { focus: false });
  app.terms.set(info.id, info);
  termCtx.set(info.id, ctx);
  joinColumn(tab, ctx, PANE_TYPES.get('terminal').create({ k: 'terminal', id: info.id }), { k: 'terminal', id: info.id });
  return info;
}
function joinColumn(tab, ctx, p, leaf) {
  panes.set(p.key, p);
  const n = leaves(tab.tree).length;
  tab.tree = { d: 'h', r: n / (n + 1), a: tab.tree, b: leaf };
  saveUiNow();
  renderContext(ctx);
  bus.emit('terminals-changed');
}
// The same for another pane kind (a pending launch's placeholder, FT72-01);
// null when that tab is gone (the caller opens a tab of its own).
export function addPaneColumn(leaf, ctx, tabId) {
  const tab = ctxUi(ctx)?.tabs.find((t) => t.id === tabId);
  const def = PANE_TYPES.get(leaf.k);
  if (!tab || !def || panes.has(paneKey(leaf))) return null;
  const p = def.create(leaf, ctx);
  if (!p) return null;
  joinColumn(tab, ctx, p, leaf);
  return p;
}
// `tab`: join that tab as a column (addTabColumn) instead of opening a new one.
// `batch` groups the launches of one action (a new task's repos) for the
// FT72-03 summary of failed initialisations (launches.js).
// note: {text, action?} shown once on the new pane's head (FT33-01); a launch
// left pending for its worktree's initialisation has no pane yet and drops it.
// `autonomy`: a lower permission level for this launch (FT8-03); full is the
// default and is not sent.
// The budget chosen for the next launch from the ＋ menu. A per-launch
// choice like team mode and permission level, kept for the next launch until
// changed; it is not a global setting.
let launchBudget = null;
// A compact per-session form, shared by create, history resume and restart.
// Undefined means keep the recorded/default policy; null explicitly clears it.
export async function codexContextDialog({ initial = null, action = '保存', title = 'Codex LD 上下文选项', navigationIntent = null } = {}) {
  const fields = [
    ['windowTokens', '上下文预算'], ['autoCompactTokens', '自动压缩阈值'],
  ].map(([key, label]) => ({ key, label, input: h('input.text', {
    type: 'text', inputmode: 'numeric', 'aria-label': `${label}（tokens）`,
    value: initial?.[key] == null ? '' : String(initial[key]), placeholder: '继承默认', autocomplete: 'off',
  }) }));
  const error = h('p.hint', { role: 'alert' });
  const body = h('div',
    fields.map(({ label, input }) => h('label.form-row', h('span', `${label}（tokens）`), input)),
    h('p.hint', '仅当前 Codex LD，恢复后保留；只在新进程生效。CLI 预算不能扩大模型或服务端能力。'),
    h('p.hint', '留空使用 CLI / profile 默认；清空两项可恢复默认。'), error);
  const ime = createImeGuard();
  const unbind = bindImeGuard(body, ime);
  const parse = () => {
    if (ime.composing) return false;
    const value = {};
    for (const { key, label, input } of fields) {
      const raw = input.value.trim();
      if (!raw) continue;
      if (!/^[0-9]+$/.test(raw) || !Number.isSafeInteger(Number(raw)) || Number(raw) <= 0) {
        error.textContent = `${label}须为 1–${Number.MAX_SAFE_INTEGER} 的整数（tokens）`;
        input.focus(); return false;
      }
      value[key] = Number(raw);
    }
    const unchanged = fields.every(({ key, input }) => input.value.trim() === (initial?.[key] == null ? '' : String(initial[key])));
    return unchanged ? {} : { codexContext: Object.keys(value).length ? value : null };
  };
  try {
    return await modal({ title, body, center: true, navigationIntent, init: (ctl) => ctl.box.classList.add('codex-context-dialog'), buttons: [
      { label: '取消', value: undefined },
      { label: '清空并恢复默认', onClick: () => ime.composing ? false : { codexContext: null } },
      { label: action, primary: true, onClick: parse },
    ] });
  } finally { unbind(); }
}

// An optional selection lifetime spans both the cold catalog and API preflight.
// Task launches with an explicit ctx need not belong to the visible context.
export async function newAgent(profile, cwd = defaultRoot(), { leader = false, prompt = '', ctx = cur(), tab = '', batch = null, note = null, autonomy = 'full', budget = null, codexContext = undefined, model = '', valid = () => true, onAccepted, openingImages } = {}) {
  const focus = focusRef();
  const ws = focus.wsID;
  if (!ws || !ctx || !cwd || !valid()) return false;
  useCLI(profile);
  // afterSetup (FT72-02): in a worktree whose initialisation has not
  // succeeded, loomd keeps the launch and starts it itself; a placeholder
  // tab stands in for the Agent until then (launches.js).
  const body = { ws, cwd, profile, context: ctx, leader, afterSetup: true, ...size() };
  const modelChoice = typeof model === 'string' ? model.trim() : '';
  if (modelChoice) body.model = modelChoice;
  if (autonomy !== 'full') body.autonomy = autonomy;
  if (budget && (budget.minutes > 0 || budget.tokens > 0 || budget.cost > 0)) body.budget = budget;
  if (prompt) body.prompt = prompt;
  if (codexContext !== undefined) body.codexContext = codexContext;
  // loomd announces a pending launch on the agents socket before this reply
  // arrives; launches.js leaves this cwd's record to the reply meanwhile.
  bus.emit('agent-request', { cwd, active: true });
  try {
    const profiles = cachedProfiles(focus.hostID) || await refreshProfiles(focus.hostID);
    if (!stillFocused(focus) || !valid()) return false;
    const chosen = profiles.find((p) => p.name.toLowerCase() === profile.toLowerCase());
    if (!chosen) throw new Error('Agent配置已变化，请刷新列表后重试。');
    body.awaitViewer = chosen.engine === 'codex';
    const res = await apiFor(focus.hostID).createAgent(body, { openingImages, onDispatch: () => {
      if (!stillFocused(focus) || !valid()) throw Object.assign(new Error('选择已过期，没有启动 Agent'), { notSent: true });
    } });
    onAccepted?.();
    if (budget) launchBudget = null; // the launch consumed the ＋ menu's choice
    // Same workspace: addTab focuses an existing terminal instead of adding a
    // second one; another workspace reads it from the list next time.
    if (!stillFocused(focus)) return false;
    // The placeholder joins `tab` like the Agent would (WF-01); the caller
    // gets the launch id so later Agents of the same task can join its tab.
    if (res?.pending) { bus.emit('launch-pending', { launch: res.launch, ctx, tab, batch }); return { pending: res.pending }; }
    bus.emit('agents-changed');
    const shown = tab ? addTabColumn(res, ctx, tab) : addTab(res, ctx, { focus: valid() });
    // FT8-03: the first Agent started with full permission says so once;
    // the pane shows one note at a time, so FT33-01's note comes after it.
    const seen = store.get(SEEN, {});
    if (showPermNote(seen, autonomy) && store.set(SEEN, { ...(seen && typeof seen === 'object' ? seen : {}), [PERM_NOTE_KEY]: true })) {
      panes.get(termKey(res.id))?.showNote(PERM_NOTE);
    } else if (note) panes.get(termKey(res.id))?.showNote(note.text, note.action);
    return shown;
  }
  catch (e) {
    if (!stillFocused(focus)) return false;
    if (e.notSent && !valid()) return false;
    if (e instanceof ApiError && e.body?.code === 'launch_pending') {
      bus.emit('launch-duplicate', { id: e.body.pending, message: e.message });
      return false;
    }
    toastError('启动 Agent 失败：', e, { context: failureContext({ hostID: focus.hostID, workspace: ws }) });
    return false;
  }
  finally { bus.emit('agent-request', { cwd, active: false }); }
}
// v1.3: the new pane starts where the focused terminal is now (cwdNow), else its start cwd.
// FT66-03: 「拆分并连到 host」 — a local shell next to an ssh/mosh/… pane that
// types the same session's line (from loomd's argv, terminal.remote.line).
// Only when the pane is on another machine now; ⌘D stays a plain split.
function splitRemoteItem(p) {
  const r = p.remote?.() && p.info.remote;
  if (!r?.line) return null;
  return { label: `拆分并连到 ${r.host}`, icon: 'splitH', title: `新窗格在本地 shell 里执行：${r.line}`, onClick: () => split(p.key, 'h', { connect: r.line }) };
}
async function split(key, dir, { connect = '' } = {}) {
  const focus = focusRef(), hostID = focus.hostID, wsID = focus.wsID;
  const hostApi = apiFor(hostID);
  const ws = wsID;
  if (!ws) return false;
  const p = panes.get(key);
  const ctx = p?.ctx;
  let tab = tabOf(ctx, key);
  if (!p || !tab) return false;
  if (ctx === cur()) exitPaneZoom(tab); // the new pane is placed in place, beside this one: show them both
  let cwd = p.info?.cwdNow && contextOf(app.ws, p.info.cwdNow) ? p.info.cwdNow : p.info?.cwd;
  if (p.kind === 'terminal' && !cwd) {
    try {
      const t = await hostApi.terminal(p.id);
      if (!stillFocused(focus) || panes.get(key) !== p) return false;
      Object.assign(p.info, t); p.info.remote = t.remote; p.info.remoteEnded = t.remoteEnded; p.update(); if (t.cwdNow && contextOf(app.ws, t.cwdNow)) cwd = t.cwdNow;
    } catch { /* use the context root */ }
  }
  cwd ||= defaultRoot(ctx);
  const request = hostApi.createTerminalIO({ ws, cwd: p.kind === 'terminal' ? (p.info?.cwd || cwd) : cwd, context: ctx, sourceTerminal: p.kind === 'terminal' ? p.id : undefined, cols: p.term?.cols || 80, rows: p.term?.rows || 24 });
  const ownSplits = typeof pendingSplits.bound === 'function' ? pendingSplits.bound(hostID) : pendingSplits;
  const pending = { tab, dir, el: h('div.pane.pane-term', { role: 'status', 'aria-label': '正在新建终端' }, h('div.xterm-host')) };
  const waiting = ownSplits.get(key) || [];
  waiting.push(pending);
  ownSplits.set(key, waiting);
  renderTab(ctx, tab);
  const removePending = () => {
    const rest = (ownSplits.get(key) || []).filter((x) => x !== pending);
    if (rest.length) ownSplits.set(key, rest); else ownSplits.delete(key);
  };
  let info, handoff;
  try { ({ info, socket: handoff } = await request); }
  catch (e) {
    removePending();
    if (!stillFocused(focus)) return false;
    if (panes.get(key) === p && tabOf(ctx, key) === tab) renderTab(ctx, tab);
    toastError('拆分失败：', e);
    return false;
  }
  removePending();
  if (!stillFocused(focus) || panes.get(key) !== p) { handoff.close(); return false; }
  // A workspace rebuild may already have discovered this terminal while the
  // create response was in flight. Reuse it, and otherwise use the rebuilt
  // tab rather than the stale object captured before the request.
  if (panes.has(termKey(info.id))) {
    handoff.close();
    if (tabOf(ctx, key) === tab && pending.box?.isConnected) renderTab(ctx, tab);
    focusTerminal(info.id);
    return true;
  }
  tab = tabOf(ctx, key);
  if (!tab) { handoff.close(); return false; }
  info = withHost(info);
  app.terms.set(info.id, info);
  termCtx.set(info.id, ctx);
  const np = PANE_TYPES.get('terminal').create({ k: 'terminal', id: info.id });
  np.handoff = handoff;
  panes.set(np.key, np);
  // FT110-01: a split in a same-direction row makes it n + 1 equal items.
  // When that changes nothing but the source leaf, the placeholder's 50/50
  // box is already the final layout and is taken over in place.
  const leaf = { k: 'terminal', id: info.id };
  const even = splitEven(tab.tree, key, dir, leaf);
  const source = leaves(tab.tree).find((l) => paneKey(l) === key);
  const splitTree = { d: dir, r: 0.5, a: source, b: leaf };
  const plain = replaceLeaf(tab.tree, key, splitTree);
  const inPlace = JSON.stringify(plain) === JSON.stringify(even);
  const canInPlace = inPlace && pending.box?.isConnected && pending.el.isConnected && !(ownSplits.get(key) || []).length && tabOf(ctx, key) === tab;
  const replaceLeafInPlace = (n, target, replacement) => {
    if (!n) return n;
    if (n.k) return paneKey(n) === target ? replacement : n;
    if (n.a?.k && paneKey(n.a) === target) { n.a = replacement; return n; }
    if (n.b?.k && paneKey(n.b) === target) { n.b = replacement; return n; }
    replaceLeafInPlace(n.a, target, replacement);
    replaceLeafInPlace(n.b, target, replacement);
    return n;
  };
  tab.tree = canInPlace ? replaceLeafInPlace(tab.tree, key, splitTree) : (inPlace ? plain : even);
  if (canInPlace && typeof visibleCache !== 'undefined') visibleCache.tabRef = null;
  tab.focus = np.key;
  saveUiNow();
  if (canInPlace) {
    // Keep the original xterm mounted: only the placeholder and its temporary
    // divider change when the PTY arrives.
    np.el._paneMount = { pane: np, generation: np.mountGeneration };
    pending.el.replaceWith(np.el);
    const sash = splitDivider(splitTree, tab);
    pending.sash.replaceWith(sash);
    pending.box._splitMount = { node: splitTree, d: dir, r: 0.5, a: pending.a, sash, b: pending.b };
    bindSplitDivider(sash, splitTree, pending.a, pending.b, pending.box);
    const view = space(ctx).tabEls.get(tab.id);
    view?.classList.remove('single');
    for (const k of leafKeys(tab.tree)) panes.get(k)?.el.classList.toggle('focused', k === np.key);
    if (view) syncPaneCloseButtons([view]);
    dedupeHeads(tab);
    applyBroadcast(tab);
    if (ctx !== cur()) bus.emit('want-context', ctx);
    activate(tab.id);
    focusNextFrame(() => np.focus(), { valid: () => !!np.el?.isConnected && np.ctx === cur() && T()?.active === tab.id });
  } else {
    focusTerminal(info.id);
  }
  // In typing order with whatever the user types next (orderedInput); the
  // pty holds it until the new shell reads its first line.
  if (connect) { np.sendNow(enc.encode(connect + '\r')); np.cwdSoon(); np.observeStartup(); }
  bus.emit('terminals-changed');
  return true;
}
// FT110-01 均分窗格 (command, tab menu, double-click on a divider): every
// row and column of this tab only. The one equalize (FT156-03).
function equalizeTab(tab) {
  const ctx = panes.get(leafKeys(tab?.tree)[0])?.ctx;
  if (!tab?.tree || !ctx) return false;
  const live = typeof ctxUi === 'function' ? ctxUi(ctx)?.tabs?.find((t) => t.id === tab.id) : tab;
  if (!live?.tree) return false;
  if (live.tree.k) { toast('当前标签只有一个窗格'); return false; }
  live.tree = equalizeAll(live.tree);
  saveUiNow();
  renderTab(ctx, live);
  return true;
}
export function equalizeFocused() {
  const t = T();
  return equalizeTab(t?.tabs.find((x) => x.id === t.active));
}
export function splitFocused(dir = 'h') {
  if (floating?.hasFocus()) { toast('先将浮动终端放回原位置，再拆分窗格'); return false; }
  const t = T();
  const tab = t?.tabs.find((x) => x.id === t.active);
  if (!tab) return newTerminal();
  return split(tab.focus || leafKeys(tab.tree)[0], dir);
}
async function closePane(key, options = {}) {
  const p = panes.get(key);
  if (!p) return;
  // Non-terminal panes coordinate their own beforeClose transactions, including
  // follow-up closes when a browser directory removes a failed transaction's group.
  if (p.kind !== 'terminal') return closePaneOnce(p, key, options);
  // A close button and a tab/batch action can reach the same pane while its
  // confirmation or DELETE is pending. Share the first action's result and
  // history metadata; a replacement pane with the same key is a new action.
  let closing = closingPanes.get(p);
  if (!closing) {
    // Failure, cancellation and rejection all release the instance for a retry.
    closing = closePaneOnce(p, key, options).finally(() => closingPanes.delete(p));
    closingPanes.set(p, closing);
  }
  return closing;
}
const closingPanes = new WeakMap();
async function closePaneOnce(p, key, { ask = true, batch = null, focusOwner, emptyBrowser = false, keepBrowser = false } = {}) {
  // Capture the workspace before any await: a switch during the confirmation
  // or the close request rebuilds app.ui, and the stale pane must not edit the
  // new page. The same workspace coming back (A→B→A) takes the normal removal
  // path below; the rebuilt list reuses the pool instance, so it is removed
  // once and no dead pane stays behind.
  const focus = focusRef();
  const closedWs = focus.wsID;
  const asked = ask && asksBeforeClose(p);
  if (asked) {
    // An Agent's conversation is in the session library and can be resumed;
    // only a plain shell is truly unrecoverable (OR-013).
    const note = await queueNoteOf([p.agent?.run], p.hostID || (typeof activeHostID === 'function' ? activeHostID() : undefined));
    if (!stillFocused(focus) || panes.get(key) !== p) return;
    const { title, body, ok } = closePaneText(p.label(), !!p.agent, bgOf([p]), note);
    if (!(await confirmDialog(title, body, { ok, danger: true }))) return;
  }
  // The page moved on while the dialog was open: keep the live terminal and
  // leave its page state alone (a return to that workspace reads it back).
  if (!stillFocused(focus) || panes.get(key) !== p) return;
  // A pane kind whose close is an action that can fail (a pending launch's
  // 取消启动, BG98-01) stays open when it does.
  if (keepBrowser && p.kind === 'browser') {
    // Collapse the browser pane locally without deleting its server tab group,
    // so the Agent's tabs remain alive in the background and can be reopened.
  } else if (emptyBrowser) {
    if (p.kind !== 'browser' || !p.canCloseEmpty?.()) return;
  } else if (p.beforeClose && !(await p.beforeClose())) return;
  if (!stillFocused(focus) || panes.get(key) !== p) return;
  // Capture the reopen record before the tab tree and Agent data go away; it
  // is stored only after the server accepted the close, under the host and
  // workspace that owned the terminal even if the page switched while the call ran.
  const closedRec = p.kind === 'terminal' ? closeRecordOf(p, key) : null;
  if (closedRec && batch) Object.assign(closedRec, { batch: batch.id, why: batch.why, slot: batch.slots.get(closedRec.tabId) || null });
  if (p.kind === 'terminal') {
    bus.emit('terminal-close-start', { hostID: p.hostID, wsID: closedWs, id: p.id });
    try { await apiFor(p.hostID).deleteTerminal(p.id); }
    catch (e) {
      if (!(e instanceof ApiError && e.status === 404)) {
        bus.emit('terminal-close-failed', { hostID: p.hostID, wsID: closedWs, id: p.id });
        if (stillFocused(focus)) toastError('关闭失败：', e);
        return;
      }
    }
    if (closedRec) recordClosedPane(p, key, closedRec, closedWs, p.hostID);
    bus.emit('terminal-closed', { hostID: p.hostID, wsID: closedWs, id: p.id });
    // Closed without a question (a shell at its prompt): say how to undo it.
    if (ask && !asked && p.info?.alive) toast(`已关闭 · ${shortcutOf('reopenClosedTerminal')} 重新打开`);
  }
  if (!stillFocused(focus)) {
    // Closed on the server while the page is elsewhere. Free the client pane
    // (dispose also takes it out of its own host's pane table, S8) but do not
    // touch the new place's layout or terminal map.
    p.dispose({ closed: true });
    forgetTerminal(p.id, p.hostID);
    if (closedRec) bus.emit('remote-terminal-closed', { hostID: p.hostID, wsID: closedWs, terminalId: p.id, run: closedRec.run });
    return !!closedRec;
  }
  if (panes.get(key) !== p) return !!closedRec; // a concurrent close already updated the page
  dropClosedPane(p, key, { owner: focusOwner, automatic: emptyBrowser });
  return !!closedRec;
}
async function closeFloatingPane(p) {
  if (!p || p.kind !== 'terminal') return false;
  let closing = closingPanes.get(p);
  if (!closing) {
    closing = (async () => {
      const hostID = p.hostID || activeHostID();
      const closedWs = p.ws || app.wsId;
      const key = p.key;
      if (asksBeforeClose(p)) {
        const note = await queueNoteOf([p.agent?.run], hostID);
        if (p.released || (typeof isFloating === 'function' && !isFloating(p))) return false;
        const { title, body, ok } = closePaneText(p.label(), !!p.agent, bgOf([p]), note);
        if (!(await confirmDialog(title, body, { ok, danger: true }))) return false;
      }
      if (p.released || (typeof isFloating === 'function' && !isFloating(p))) return false;
      const card = p.card?.() || null;
      const u = p.info?.unmanaged || p.info?.unmanagedExited;
      const a = p.info?.agent;
      const source = a ? a.source : u?.session?.source;
      const byWs = typeof app.agentsByWs?.bound === 'function' ? app.agentsByWs.bound(hostID) : null;
      const wsCards = (closedWs && byWs?.get(closedWs)) || [];
      const closedRec = {
        kind: a ? 'agent' : u?.engine ? 'unmanaged' : 'shell',
        context: p.ctx || '', cwd: p.info?.cwdNow || p.info?.cwd || '', title: p.label(),
        pinned: p.info?.pinned === true, pane: key, tabId: null, placement: null, tabIndex: null,
        engine: a?.engine || u?.engine || '', profile: a?.profile || u?.name || '',
        session: a?.session || u?.session?.id || '', ...(source ? { source } : {}),
        run: a?.run || '', leader: a?.leader === true || card?.leader === true,
        fork: a?.fork || card?.fork?.run || '', race: raceOfRun(wsCards, a?.run || ''),
        closedAt: new Date().toISOString(),
      };
      bus.emit('terminal-close-start', { hostID, wsID: closedWs, id: p.id });
      try { await apiFor(hostID).deleteTerminal(p.id); }
      catch (e) {
        if (!(e instanceof ApiError && e.status === 404)) {
          bus.emit('terminal-close-failed', { hostID, wsID: closedWs, id: p.id });
          toastError('关闭失败：', e);
          return false;
        }
      }
      if (closedWs) recordClosedPane(p, key, closedRec, closedWs, hostID);
      const v = typeof visited?.bound === 'function' ? visited.bound(hostID) : null;
      if (closedWs && v?.has(closedWs)) v.set(closedWs, v.get(closedWs).filter((t) => t?.id !== p.id));
      bus.emit('terminal-closed', { hostID, wsID: closedWs, id: p.id });
      if (stillFocused({ hostID, wsID: closedWs }) && panes.get(key) === p) {
        dropClosedPane(p, key);
      } else {
        p.dispose({ closed: true });
        forgetTerminal(p.id, hostID);
        bus.emit('remote-terminal-closed', { hostID, wsID: closedWs, terminalId: p.id, run: closedRec.run });
        if (hostFocused(hostID)) bus.emit('terminals-changed', { terminalListChanged: false });
      }
      return true;
    })().finally(() => closingPanes.delete(p));
    closingPanes.set(p, closing);
  }
  return closing;
}
// FT13-02 「重启」: the restarted Agent's new terminal takes the old pane's
// place (same tab, same split, focus). False when this page does not show the
// old one; the new terminal is then placed like any other on the next load.
export function swapTerminal(oldId, info, hostID = activeHostID()) {
  const eqHost = (a, b) => (typeof sameHostID === 'function' ? sameHostID(a, b) : String(a || 'self').toLowerCase() === String(b || 'self').toLowerCase());
  const activeHost = activeHostID();
  const sameActiveHost = eqHost(hostID, activeHost);
  const key = termKey(oldId);
  const p = floating?.pane?.id === oldId && eqHost(floating.pane.hostID || activeHost, hostID)
    ? floating.pane
    : (sameActiveHost ? panes.get(key) : null);
  if (!p || !info?.id || (sameActiveHost && panes.has(termKey(info.id)))) return false;
  const ctx = p.ctx;
  const floated = floating?.owns(p);
  if (floated) {
    floating.replace(info.id);
    if (p.ws !== app.wsId || !sameActiveHost || !eqHost(p.hostID || activeHost, activeHost)) {
      p.dispose({ closed: true });
      floating.resolve();
      bus.emit('terminals-changed');
      return true;
    }
  }
  const tab = tabOf(ctx, key);
  p.dispose({ closed: true });
  panes.delete(key);
  app.terms.delete(oldId);
  termCtx.delete(oldId);
  const stamped = info.hostID ? info : { ...info, hostID: p.hostID || activeHostID() };
  app.terms.set(info.id, stamped);
  termCtx.set(info.id, ctx);
  const leaf = { k: 'terminal', id: info.id };
  const np = PANE_TYPES.get('terminal').create(leaf);
  panes.set(np.key, np);
  const s = spaces.get(ctx);
  if (s) s.order = s.order.map((x) => (x === key ? np.key : x));
  if (tab) {
    tab.tree = replaceLeaf(tab.tree, key, leaf);
    if (tab.focus === key) tab.focus = np.key;
  }
  saveUiNow();
  if (floated) floating.attach(np, { focus: false });
  renderContext(ctx);
  renderTabs();
  if (!floated && tab && tab.focus === np.key && ctx === cur()) focusTerminal(info.id);
  bus.emit('terminals-changed');
  return true;
}
// The terminal is gone on the server: remove its pane from the visible page.
function dropClosedPane(p, key, { owner, automatic = false } = {}) {
  const ctx = p.ctx;
  const tab = tabOf(ctx, key);
  // Background retirement may hand off a removed pane's keyboard, or claim
  // loose focus. An existing dialog/search/composer keeps its keyboard.
  const canRestoreFocus = () => {
    const active = document.activeElement;
    return active === null || active === document.body || active === document.documentElement || p.el.contains(active);
  };
  const restoreFocus = !automatic || canRestoreFocus();
  p.dispose({ closed: true, automatic });
  panes.delete(key);
  forgetTerminal(p.id, p.hostID);
  app.terms.delete(p.id);
  termCtx.delete(p.id);
  const s = spaces.get(ctx);
  if (s) s.order = s.order.filter((x) => x !== key);
  const c = ctxUi(ctx);
  if (tab) {
    // FT110-01: an equal row stays equal; a dragged one keeps its ratios.
    tab.tree = removeEven(tab.tree, key);
    if (!tab.tree) {
      const i = c.tabs.indexOf(tab);
      c.tabs.splice(i, 1);
      broadcasts.delete(tab.id);
      broadcastMeta.delete(tab.id);
      broadcastWs.delete(tab.id);
      if (c.active === tab.id) {
        const previous = p.kind === 'file' && c.tabs.find(t => t.id === p.returnTab);
        c.active = (previous || c.tabs[i] || c.tabs[i - 1])?.id || null;
      }
    } else if (tab.focus === key) tab.focus = leafKeys(tab.tree)[0];
  }
  saveUiNow();
  if (tab?.tree) reconcileBroadcast(tab);
  const renderOwner = automatic ? document.activeElement : null;
  renderContext(ctx, [tab, c.tabs.find((entry) => entry.id === c.active)]);
  // Collapsing a split re-parents surviving inputs and blurs them to body.
  // Restore that exact visible control, as in terminal-list reconciliation;
  // do not replace/cancel deferred focus requests or a new keyboard owner.
  const active = automatic ? document.activeElement : null;
  if (renderOwner && renderOwner !== active && (!active || active === document.body || active === document.documentElement)
    && renderOwner.isConnected && renderOwner.getClientRects().length) renderOwner.focus({ preventScroll: true });
  // Rendering can establish a new owner synchronously; focusNextFrame also
  // preserves owners that arrive before its deferred callback runs.
  if (ctx === cur() && restoreFocus && (!automatic || canRestoreFocus()) && !focusActive({ owner })) focusEmpty(ctx, { owner });
  // Closing these views does not change Agent state; other pane kinds retain the refresh.
  if (p.kind !== 'transcript') bus.emit('agents-changed');
  bus.emit('terminals-changed', { terminalListChanged: p.kind === 'terminal' });
}
// FT16-02: what is still queued for the Agents being closed. A card of this
// page that shows none needs no request; a run without a card here (the
// sidebar's other workspaces) is asked. `hostID` names the host the run lives
// on: the overview's 全部主机 may close a terminal of another host.
export async function queueNoteOf(runs, hostID = activeHostID()) {
  const hostApi = apiFor(hostID);
  let n = 0;
  const texts = [];
  for (const run of runs) {
    const card = run && sameHostID(hostID, activeHostID()) ? app.agents.get(run) : null;
    if (!run || (card && !card.queued)) continue;
    try {
      const v = await hostApi.queue(run);
      const items = [...v.items, ...(v.later || [])];
      n += items.length;
      texts.push(...items.map((it) => it.text));
    } catch { n += card?.queued || 0; }
  }
  return queueNote(n, texts);
}
// D70 (ST-08): a plain shell at its prompt closes without a question.
// FT120-02: the background commands of the Agents among these panes.
function bgOf(list) {
  const cards = list.map((p) => (p?.agent ? p.card?.() : null)).filter((c) => c?.state === 'done' && c.backgroundCommands > 0);
  return { count: cards.reduce((n, c) => n + c.backgroundCommands, 0), names: cards.flatMap((c) => c.backgroundNames || []) };
}
function asksBeforeClose(p) {
  return closeNeedsConfirm({ alive: !!p?.info?.alive, agent: !!p.agent, cli: !!p.info?.unmanaged?.engine, recs: p.blocks?.recs });
}
const closeTab = (tabId) => closeTabs([tabId], 'tab');
// FT46-01: the panes closed by one user action form one 最近关闭 batch when
// more than one terminal goes. Each record carries the batch id and its tab's
// layout from before the first close, so ⌘⇧T rebuilds the tabs and splits.
// Resolves to how many terminals were recorded.
async function closeBatch(keys, why) {
  const focus = focusRef();
  const targets = keys.map((key) => ({ key, pane: panes.get(key) }));
  const terms = keys.filter((k) => panes.get(k)?.kind === 'terminal');
  let batch = null;
  if (terms.length > 1) {
    const slots = new Map();
    for (const k of terms) {
      const ctx = panes.get(k).ctx;
      const tab = tabOf(ctx, k);
      const all = ctxUi(ctx).tabs;
      if (tab && !slots.has(tab.id)) slots.set(tab.id, { tree: tab.tree, prev: all.slice(0, all.indexOf(tab)).map((x) => x.id).reverse() });
    }
    batch = { id: newClosedId(), why, slots };
  }
  // One close action keeps its original focus owner across every awaited
  // pane close; a search or dialog that takes the keyboard in between wins.
  const focusOwner = document.activeElement;
  let n = 0;
  for (const { key, pane } of targets) {
    if (!stillFocused(focus)) break;
    if (panes.get(key) === pane && await closePane(key, { ask: false, batch, focusOwner })) n++;
  }
  return n;
}
const batchClosedToast = (n) => toast(`已关闭 ${n} 个终端 · ${shortcutOf('reopenClosedTerminal')} 重新打开这 ${n} 个`);
// One question for every tab being closed (ST-06 关闭其他/右侧), naming what
// still runs; then each pane closes without asking again.
async function closeTabs(ids, why) {
  const focus = focusRef();
  const ctx = cur();
  const stillHereCtx = () => stillFocused(focus) && cur() === ctx;
  const tabIds = [...new Set(ids)];
  const currentTabs = () => {
    const list = ctxUi(ctx)?.tabs || [];
    return tabIds.map((id) => list.find((t) => t.id === id)).filter(Boolean);
  };
  const tabs = currentTabs();
  if (!tabs.length) return;
  const keys = tabs.flatMap((tab) => leafKeys(tab.tree));
  const snap = new Map(keys.map((k) => [k, panes.get(k)]).filter(([, p]) => p));
  const stillHere = (k) => snap.has(k) && panes.get(k) === snap.get(k);
  const currentKeys = (list = currentTabs()) => {
    const seen = new Set();
    return list.flatMap((tab) => leafKeys(tab.tree)).filter((k) => {
      if (seen.has(k) || !stillHere(k)) return false;
      seen.add(k);
      return true;
    });
  };
  const live = currentKeys(tabs).filter((k) => asksBeforeClose(snap.get(k)));
  // AG-15: the question also names the messages still queued for them.
  const queued = live.length ? await queueNoteOf(live.map((k) => snap.get(k).agent?.run)) : '';
  if (!stillHereCtx()) return;
  const liveText = (list) => closeTabText(list.map((k) => `「${snap.get(k).label()}」`).join('、'), list.length, list.filter((k) => snap.get(k).agent).length, bgOf(list.map((k) => snap.get(k))), queued);
  // FT19-01: a tile tab first asks whether its panes go back where they were.
  const activeTabs = currentTabs();
  if (!activeTabs.length) return;
  const tiles = activeTabs.filter(isTileTab);
  const tileLive = currentKeys(activeTabs).filter((k) => asksBeforeClose(snap.get(k)));
  const tile = tiles.length ? await confirmTileClose(tiles, tileLive.length ? liveText(tileLive).body : '') : null;
  if (tile === 'cancel' || !stillHereCtx()) return;
  if (tile === 'back') {
    const tileIds = new Set(tiles.map((t) => t.id));
    const rest = currentTabs().filter((t) => !tileIds.has(t.id));
    if (rest.length) await closeTabs(rest.map((t) => t.id), why);
    return;
  }
  const confirmed = new Set(tile === 'end' ? tileLive : []);
  const askKeys = currentKeys();
  const needAsk = askKeys.filter((k) => !confirmed.has(k) && asksBeforeClose(snap.get(k)));
  if (needAsk.length) {
    const { title, body, ok } = liveText(needAsk);
    if (!(await confirmDialog(title, body, { ok, danger: true })) || !stillHereCtx()) return;
    for (const k of needAsk) confirmed.add(k);
  }
  const survivingTabs = currentTabs();
  const targetKeys = currentKeys(survivingTabs).filter((k) => confirmed.has(k) || !asksBeforeClose(snap.get(k)));
  if (!targetKeys.length) return;
  const targetSet = new Set(targetKeys);
  const asked = tile === 'end' || confirmed.size > 0;
  const silent = targetKeys.some((k) => snap.get(k)?.info?.alive) && !asked;
  for (const tab of survivingTabs) {
    if (!leafKeys(tab.tree).some((k) => targetSet.has(k))) continue;
    // Its panes disappear one by one; do not toast 「只剩一个终端」 mid-close.
    const wasBroadcasting = broadcasts.delete(tab.id);
    broadcastMeta.delete(tab.id);
    broadcastWs.delete(tab.id);
    if (wasBroadcasting) { applyBroadcast(tab); bus.emit('broadcast-changed'); }
  }
  const n = await closeBatch(targetKeys, why);
  if (n > 1) batchClosedToast(n);
  else if (n === 1 && silent) toast(`已关闭 · ${shortcutOf('reopenClosedTerminal')} 重新打开`);
}

// FT15-02 收拾这个上下文…: every terminal of the current context in one
// checklist, preselecting only what is safe to put away (tidyPreselect). The
// user adds or removes rows; nothing closes without the button, and nothing
// runs on a timer. A row whose state changed while the list was open (a shell
// started a command, an Agent got a new result) is left open.
function tidyState(p) {
  const card = p.agent ? p.card() : null;
  return tidyRow({
    alive: !!p.info?.alive, agent: !!p.agent, cli: !!p.info?.unmanaged?.engine, status: p.status(), unread: !!p.unread?.(),
    recs: p.blocks?.recs, background: card?.backgroundCommands, label: card ? stateLabel(card) : '',
  });
}
function openTidy() {
  const ctx = cur();
  const c = ctx && ctxUi(ctx);
  const keys = (c?.tabs || []).flatMap((t) => leafKeys(t.tree)).filter((k) => panes.get(k)?.kind === 'terminal');
  if (!keys.length) { toast('这个上下文没有终端'); return false; }
  const rows = keys.map((key) => {
    const p = panes.get(key);
    const st = tidyState(p);
    const cb = h('input', { type: 'checkbox', checked: st.pick ? 'checked' : undefined, onchange: () => sync() });
    const el = h('label.list-row.session-row.tidy-row', { role: 'listitem', dataset: { pane: key } }, cb,
      h('span.closed-logo', p.agent || p.info?.unmanaged?.engine ? cliLogo(p.agent?.profile || p.info.unmanaged.name || p.info.unmanaged.engine, p.agent?.engine || p.info.unmanaged.engine) : icon('terminal')),
      h('span.session-main', h('span.nm', p.label()), h('span.sub', shortCwd(p.info?.cwdNow || p.info?.cwd || ''))),
      h('span.session-time' + (st.pick ? '' : '.tidy-busy'), st.text));
    return { key, p, text: st.text, cb, el };
  });
  let okBtn = null;
  const sync = () => {
    const n = rows.filter((r) => r.cb.checked).length;
    if (!okBtn) return;
    okBtn.textContent = n ? `关闭 ${n} 个` : '关闭';
    okBtn.disabled = !n;
  };
  return modal({
    title: '收拾这个上下文',
    body: h('div', h('p.tidy-note', '已勾选做完且看过的 Agent、停在提示符的终端。关闭的这一批可在「最近关闭」里整批重新打开。'),
      h('div.session-list', { role: 'list', 'aria-label': '这个上下文的终端' }, rows.map((r) => r.el))),
    buttons: [{ label: '取消', value: null }, { label: '关闭', value: true, danger: true }],
    init: (ctl) => { okBtn = ctl.box.querySelector('footer .btn.danger'); sync(); },
  }).then(async (go) => {
    if (go !== true) return false;
    const chosen = rows.filter((r) => r.cb.checked);
    const keep = chosen.filter((r) => panes.get(r.key) === r.p && tidyState(r.p).text !== r.text);
    const close = chosen.filter((r) => panes.get(r.key) === r.p && !keep.includes(r));
    if (!close.length && !keep.length) return false;
    // Rows checked by hand that still run: one question naming them, as
    // closing their tabs would ask. 取消 closes nothing.
    const live = close.filter((r) => tidyState(r.p).ask);
    if (live.length) {
      const names = live.map((r) => `「${r.p.label()}」`).join('、');
      const { body, ok } = closeTabText(names, live.length, live.filter((r) => r.p.agent).length, bgOf(live.map((r) => r.p)));
      if (!(await confirmDialog('关闭这些终端？', body, { ok, danger: true }))) return false;
    }
    const n = close.length ? await closeBatch(close.map((r) => r.key), 'tidy') : 0;
    if (keep.length) toast(`${keep.map((r) => `「${r.p.label()}」`).join('、')}状态有变化，没有关闭${n ? `；已关闭 ${n} 个` : ''}`, 'warn');
    else if (n > 1) batchClosedToast(n);
    else if (n) toast(`已关闭 · ${shortcutOf('reopenClosedTerminal')} 重新打开`);
    return n > 0;
  });
}
// The sidebar's Agent menu: close a terminal this page shows, with the same
// confirmation and 最近关闭 record as its tab. False: no pane here.
// FT144-01: end a terminal without asking (the caller listed it and the user
// chose to end it). Its pane goes the normal way when this page shows it.
// true when it is gone (already gone counts).
export async function endTerminal(id, { hostID = activeHostID(), failedFork = null } = {}) {
  const hostApi = apiFor(hostID);
  const key = termKey(id);
  if (failedFork) {
    // A failed run can leave behind a live shell, including new user work.
    // Only a dead PTY of this exact run may bypass the ordinary close
    // question. PTY ids name one incarnation; a restart gets a different id.
    const focus = focusRef(), p = paneOf(id, hostID);
    const matchesPane = () => paneOf(id, hostID) === p && (!p ||
      (p.hostID === hostID && p.ws === failedFork.ws && (!p.agent || p.agent.run === failedFork.run)));
    if (focus.hostID !== hostID || !failedFork.run || !failedFork.ws || !matchesPane()) return false;
    const [info, card] = await Promise.all([hostApi.terminal(id), hostApi.agent(failedFork.run)]);
    if (!stillFocused(focus) || !matchesPane() || info.id !== id || info.ws !== failedFork.ws || info.alive !== false ||
        (info.agent && info.agent.run !== failedFork.run) || card.run !== failedFork.run || card.ws !== failedFork.ws || card.terminal !== id ||
        !['done', 'error'].includes(card.state) || !earlyEnd(card) || !endReason(card)) return false;
    if (p && focus.wsID === failedFork.ws && panes.get(key) === p) {
      await closePane(key, { ask: false }); return !panes.bound(hostID).has(key);
    }
  } else if (hostID === activeHostID() && panes.has(key)) { await closePane(key, { ask: false }); return !panes.bound(hostID).has(key); }
  try { await hostApi.deleteTerminal(id); return true; }
  catch (e) { if (e instanceof ApiError && e.status === 404) return true; if (failedFork) throw e; return false; }
}
export function closeTerminal(id) {
  if (!panes.has(termKey(id))) return false;
  closePane(termKey(id));
  return true;
}
export function closeFocused() {
  if (floating?.hasFocus()) return floating.close();
  if (pendingNewTab?.draft && pendingNewTab.ctx === cur()) { pendingNewTab.close(); return true; }
  const t = T();
  const tab = t?.tabs.find((x) => x.id === t.active);
  if (!tab) return false;
  const pane = focusedPane();
  if (pane?.kind === 'file') pane.close(pane.current);
  else closePane(pane?.key || tab.focus || leafKeys(tab.tree)[0]);
  return true;
}
// R-06: xterm lifts text below 4.5:1 against its cell background (VS Code's
// default); ANSI black on the pane background is 1.11:1 otherwise.
const minContrast = () => (app.settings.termMinContrast === false ? 1 : 4.5);
// R-07: Option as Meta (readline ⌥B/⌥F/⌥D) is opt-in; off keeps ⌥ for special characters.
const optionIsMeta = () => isMac && optionIsMetaFor(app.settings.termOptionMeta); // TM-09: 'left' is handled per key
// FT61-04 ①: xterm's accessibility tree (rows a screen reader can read). Off by
// default: a TUI that spins or redraws would be read out without end.
const screenReader = () => app.settings.termScreenReader === true;
export const terminalHasFocus = () => !!document.activeElement?.closest?.('#center .xterm, .floating-terminal .xterm');
// A-01: a full-screen program (alternate screen) in the focused terminal owns the function keys.
export function focusedTerminalIsFullScreen() {
  const key = document.activeElement?.closest?.('.pane')?.dataset?.pane;
  return (floating?.hasFocus() ? floating.pane : panes.get(key))?.term?.buffer?.active?.type === 'alternate';
}
// A-01: the keyboard onto the current tab of the strip (roving tabindex).
export function focusTabStrip() {
  const el = tabsEl?.querySelector('.tab[aria-selected="true"]') || tabsEl?.querySelector('.tab');
  if (!el || el.offsetParent === null) return false;
  el.focus();
  return true;
}

// In-place rename (Orca-style): the tab's label becomes an input. Enter saves,
// Esc reverts, blur saves; a failed save keeps the draft and the original title.
function tabIdOf(p) {
  return T()?.tabs.find((tab) => treeHasKey(tab.tree, p.key))?.id || null;
}
function focusTabEl(tabId, owner = document.activeElement) {
  if (!tabId || !tabsEl) return;
  const el = () => tabsEl.querySelector(`.tab[data-tab="${CSS.escape(tabId)}"]`);
  focusNextFrame(() => el()?.focus(), {
    owner,
    valid: () => !!T()?.tabs.find((x) => x.id === tabId) && !!el()?.isConnected,
  });
}
const canRename = (p) => !!p && (p.kind === 'terminal' || typeof p.rename === 'function');
const renameTitle = (p) => typeof p.renameTitle === 'function' ? p.renameTitle() : p.label();
function beginRename(p) {
  if (!canRename(p)) return false;
  if (renaming?.pane === p) {
    tabsEl?.querySelector(`.tab-rename[data-rename-id="${CSS.escape(p.id)}"]`)?.focus();
    return true;
  }
  const title = renameTitle(p);
  renaming = { id: p.id, key: p.key, pane: p, value: title, original: title, saving: false, error: null, focusPending: true, composing: false, ime: createImeGuard() };
  renderTabs();
  return true;
}
function tabRenameInput(ren, p) {
  const ime = ren.ime;
  const input = h('input.tab-rename', {
    type: 'text', value: ren.value, placeholder: '留空恢复自动标题', 'aria-label': `重命名${p.kind === 'browser' ? '浏览器' : p.agent ? ' Agent' : '终端'} ${ren.original}（留空恢复自动标题）`, 'aria-invalid': ren.error ? 'true' : undefined,
    spellcheck: 'false', autocomplete: 'off', disabled: ren.saving || undefined, dataset: { renameId: p.id },
    oninput: (e) => {
      ren.value = e.target.value;
      ren.error = null;
      e.target.removeAttribute('aria-invalid');
      e.target.closest('.tab')?.classList.remove('rename-error');
    },
    onclick: (e) => e.stopPropagation(),
    ondblclick: (e) => e.stopPropagation(),
    onpointerdown: (e) => e.stopPropagation(),
    onblur: () => {
      if (ren.rendering) return;
      // A click/context menu may move focus before the IME has delivered its
      // final input. Blur still saves, but only after compositionend settles.
      if (ren.composing) { ren.saveAfterComposition = true; return; }
      commitRename(p, { refocus: false, state: ren });
    },
    onkeydown: (e) => {
      e.stopPropagation();
      if (renaming !== ren) return;
      // Candidate keys, and WebKit's unmarked redispatch after compositionend,
      // belong to the IME; they must not save/close the rename.
      if (ime.ownsKeyDown(e)) return;
      if (e.key === 'Enter') { e.preventDefault(); commitRename(p, { refocus: true, state: ren }); }
      else if (e.key === 'Escape') { e.preventDefault(); cancelRename(p, ren); }
      else if (e.key === 'ArrowDown' && !e.altKey && !e.ctrlKey && !e.metaKey && !e.shiftKey && useRenameLatest()) e.preventDefault();
    },
    oncompositionstart: () => { ren.composing = true; },
    oncompositionend: (e) => {
      ren.composing = false;
      ren.value = e.target.value;
      // Some engines dispatch the last input after compositionend. Let it land
      // before a blur-initiated save reads the draft.
      setTimeout(() => {
        if (renaming !== ren || ren.composing || !ren.saveAfterComposition) return;
        ren.saveAfterComposition = false;
        commitRename(p, { refocus: false, state: ren });
      }, 0);
    },
  });
  bindImeGuard(input, ime);
  return input;
}
function cancelRename(p, state = renaming) {
  if (!state || renaming !== state || state.pane !== p) return false;
  const focusOwner = document.activeElement;
  renaming = null;
  renderTabs();
  focusTabEl(tabIdOf(p), focusOwner);
  return true;
}
async function commitRename(p, { refocus = false, state = renaming } = {}) {
  const st = state;
  if (!st || renaming !== st || st.pane !== p || st.saving) return false;
  // Keep the owner from the explicit action, not from after the async save:
  // a palette/dialog/composer/other tab focused during the wait must win.
  const focusOwner = document.activeElement;
  const next = st.value.trim();
  // An empty value is an explicit clear: it goes to the server and restores
  // the automatic title. Only an unchanged draft is a no-op.
  if (next === st.original) {
    if (renaming !== st) return true;
    renaming = null;
    if (refocus) { renderTabs(); focusTabEl(tabIdOf(p), focusOwner); } // an explicit Enter/Esc may take the focus back
    else setTimeout(() => { if (!renaming) renderTabs(); }, 0); // let a click on another tab finish first
    return true;
  }
  st.saving = true;
  st.error = null;
  if (typeof clearRenameLatest === 'function') clearRenameLatest();
  // Keep the strip (and the element the user just clicked) alive while the
  // request runs; disabling this input is enough to stop a second commit.
  const liveInput = renaming === st ? tabsEl?.querySelector(`.tab-rename[data-rename-id="${CSS.escape(p.id)}"]`) : null;
  if (liveInput) liveInput.disabled = true;
  try {
    if (typeof p.rename === 'function') {
      await p.rename(next);
    } else if (p.agent) {
      // The tab of an Agent is named by the Agent, so rename the Agent (the
      // same thing the drawer's pencil does) instead of setting a terminal
      // title that the tab would never show. The next Agent push carries the
      // automatic title when the field was cleared.
      await agentRename(p, next);
    } else {
      const info = await apiFor(p.hostID).renameTerminal(p.id, next);
      // PUT owns title/pinned. The shared title path keeps the current CLI
      // and applies the complete response's omitted false pin consistently.
      applyTerminalTitle(p.hostID, p.id, info.title, info.pinned === true);
    }
    if (renaming !== st) return true;
    renaming = null;
    renderTabs();
    if (refocus) focusTabEl(tabIdOf(p), focusOwner);
    return true;
  } catch (e) {
    if (renaming !== st) return false;
    st.saving = false;
    st.error = e?.message || String(e); // keep the draft and the original title
    st.focusPending = refocus;
    renderTabs();
    toastError('重命名失败：', e);
    return false;
  }
}
function rename(p) {
  if (!canRename(p)) return false;
  if (!isFloating(p) && p.hostID === activeHostID() && (T()?.tabs || []).some((tab) => tabLabelPane(tab) === p)) {
    return beginRename(p);
  }
  void renamePaneDialog(p);
  return true;
}
async function renamePaneDialog(p) {
  const original = renameTitle(p);
  const next = await promptDialog(`重命名${p.agent ? ' Agent' : '终端'}`, { value: original, label: '标题（留空恢复自动标题）' });
  if (next == null) return false;
  const trimmed = next.trim();
  if (trimmed === original) return true;
  try {
    if (typeof p.rename === 'function') {
      await p.rename(trimmed);
    } else if (p.agent) {
      await agentRename(p, trimmed);
      if (isFloating(p)) floating?.paint();
    } else {
      const info = await apiFor(p.hostID).renameTerminal(p.id, trimmed);
      applyTerminalTitle(p.hostID, p.id, info.title, info.pinned === true);
    }
    toast('已重命名');
    return true;
  } catch (e) {
    toastError('重命名失败：', e);
    return false;
  }
}
// The pane a tab is named after (its label), the one its rename edits.
function tabLabelPane(tab) {
  return tab ? panes.get(tab.focus) || panes.get(leafKeys(tab.tree)[0]) || null : null;
}
// UN-L: the plan chip of an Agent pane, opened from the keyboard (tab menu,
// palette). The tab's chip is the anchor; the sidebar row's is the fallback.
const agentPlan = (p) => (p?.agent ? planOf({ plan: p.card?.()?.plan }) : null);
function showPlanOf(p) {
  if (!agentPlan(p)) return false;
  const run = p.agent.run;
  return openPlan(['tab:' + run, 'row:' + run], () => p.card?.()?.plan, { fallbackAnchor: isFloating(p) ? p.head : null });
}
function tabMenu(x, y, tab, p) {
  const ids = (T()?.tabs || []).map((t) => t.id);
  const others = ids.filter((id) => id !== tab.id);
  const right = ids.slice(ids.indexOf(tab.id) + 1);
  contextMenu(x, y, [
    p.kind === 'terminal' ? { label: isFloating(p) ? '放回原位置' : '放入浮动终端', icon: 'terminal', onClick: () => isFloating(p) ? floating.close() : floating.open(p) } : null,
    canRename(p) ? { label: '重命名', title: '在当前标签上直接编辑', icon: 'edit', onClick: () => rename(p) } : null,
    { label: '向右拆分', icon: 'splitH', onClick: () => split(p.key, 'h') },
    { label: '向下拆分', icon: 'splitV', onClick: () => split(p.key, 'v') },
    p.kind === 'terminal' ? splitRemoteItem(p) : null,
    { label: '均分窗格', icon: 'splitH', disabled: !!tab.tree?.k, onClick: () => equalizeTab(tab) },
    ...unsplitItems(tab, p.key),
    ...(tab === activeTab() ? [zoomItem(p.key)] : []),
    ...dockItems(tab),
    tileTabMenuItem(),
    isTileTab(tab) ? { label: '放回原处', icon: 'restore', title: '把平铺的终端放回各自原来的标签', onClick: () => untileTab(tab) } : null,
    { label: broadcasting(tab) ? '停止广播' : '广播输入到本标签的所有终端', icon: 'send',
      title: broadcasting(tab) ? '停止把键盘输入和粘贴发送到本标签的其它终端' : '键盘输入和粘贴同时发送到本标签的其它普通终端；Agent 终端不接收',
      disabled: !broadcasting(tab) && broadcastPanesOf(tab).length < 2,
      onClick: () => toggleBroadcast(tab) },
    '-',
    p.agent ? { label: '查看会话信息', icon: 'agents', onClick: () => bus.emit('open-agent', p.agent.run) } : null,
    p.agent ? interruptItem(app.agents.get(p.agent.run)) : null,
    p.agent ? restartItem(app.agents.get(p.agent.run)) : null,
    p.agent ? { label: '重置状态', icon: 'refresh', title: '把这个 Agent 显示为已完成，忽略之前的问题和卡住的运行状态', onClick: () => bus.emit('agent-reset', { run: p.agent.run, hostID: p.hostID, wsID: p.ws }) } : null,
    agentPlan(p) ? { label: `查看计划（${chipText(agentPlan(p))}）`, icon: 'task', onClick: () => showPlanOf(p) } : null,
    '-',
    p.kind === 'terminal' ? { label: '复制当前目录', icon: 'copy', onClick: () => copyText(p.info.cwdNow || p.info.cwd, '已复制当前目录') } : null,
    { label: '重新打开关闭的终端', icon: 'restore', disabled: !readClosed().length, title: readClosed().length ? undefined : '没有最近关闭的终端', onClick: () => reopenLastClosed() },
    { label: '收拾这个上下文…', icon: 'check', title: '列出这个上下文的终端，预选做完的 Agent 和空闲终端，确认后一起关闭', onClick: () => openTidy() },
    '-',
    { label: '关闭标签', icon: 'x', danger: true, onClick: () => closeTab(tab.id) },
    { label: '关闭其他标签', icon: 'x', danger: true, disabled: others.length === 0, onClick: () => closeTabs(others, 'others') },
    { label: '关闭右侧标签', icon: 'x', danger: true, disabled: right.length === 0, onClick: () => closeTabs(right, 'right') },
  ].filter(Boolean), { label: '标签菜单' });
}

// FT33-01 ③: the note on an Agent started where others already write, with
// a jump to the first of them (the daily review's open path: switch
// workspace, then its live terminal; a task opens its process pane).
function sameCheckoutNote(users) {
  const text = sameCheckoutText(users);
  if (!text) return null;
  const a = users[0];
  return { text, action: { label: '跳到它', run: () => bus.emit('digest-open', a.task ? { id: a.task, kind: 'task' } : { id: a.run, ws: a.ws }) } };
}

// ＋ menu: terminal or agent CLI in the context's directory. Multi-repo
// contexts list their repos first (last used checked); Option/Alt+click lists
// every root of the workspace.
// cwd (FT12-03): launch in that directory of the current context; no repository choice.
function addMenuAnchor() {
  return addBtn.getClientRects().length ? addBtn : root.querySelector('.workspace-tools');
}
export async function openAddMenu(anchor = addMenuAnchor(), { any = false, agentsOnly = false, cwd = null, leader: startLeader = false } = {}) {
  const hostApi = apiFor(activeHostID());
  const ctx = cur();
  if (!ctx) return false;
  const r = anchor?.getBoundingClientRect?.() || { left: innerWidth / 3, bottom: 80 };
  const recent = store.get(RECENT_CLIS(), []);
  const ws = app.ws;
  const menuHost = activeHostID();
  // The last successful catalog of this host (memory, then localStorage) and
  // the cached quick-command rows paint the menu immediately; both refreshes
  // then update the open menu in place (F4). null profiles means this page has
  // never seen this host's catalog: paint a loading row, replaced by rows or
  // an error (F5).
  let profiles = cachedProfiles(menuHost);
  let groups = profiles ? groupProfiles(profiles, recent) : [];
  let profilesError = null;
  let extras = [];
  if (!agentsOnly) for (const snapshot of addMenuSnapshots) {
    const rows = snapshot(ws?.projectId || '');
    if (rows) extras.push(...rows);
  }
  // Team mode is chosen for this launch only. It is deliberately not stored
  // as the next default: an ordinary Agent stays the default. 「新建团队
  // Leader…」 opens the menu with it already ticked.
  let leader = startLeader;
  let codexContext;
  // FT33-01/FT21-01: who works in each checkout and each CLI's load, read
  // once from loomd after the menu paints; until it answers (or when it
  // fails) the rows are as before. isolate (「在新工作树里启动」) is for this
  // launch only; rescan is FT8-02's 「重新检测」: idle | running | none | err:<text>.
  let hints = null;
  let isolate = false;
  let rescan = 'idle';
  // FT77-03: a root whose rules are only in CLAUDE.md gets 「附上 CLAUDE.md」
  // for Codex rows, unchecked; it appears once loomd has answered.
  let attach = false;
  const codexGap = () => codexRulesOf.bound(menuHost).get(chosen) || [];
  // FT8-03: so is the permission level; the row says what the default is,
  // and opens the lower levels in place.
  let level = 'full';
  let levelsOpen = false;
  // FT117-01: in a task's worktree the Agent is told the task (requirement,
  // the other repos' worktrees) unless this launch turns it off.
  let withBrief = true;
  const roots = cwd ? [cwd] : any ? ws.roots.map((x) => x.path) : contextRoots(ws, ctx);
  let chosen = cwd || (any ? (defaultRoot(ctx) || roots[0]) : defaultRoot(ctx));
  const name = (p) => { const x = ws.roots.find((y) => y.path === p); return !x ? basename(p) : any ? x.name : contextLabel(ws, 'root:' + p).name; };
  const rescanProfiles = () => {
    if (rescan === 'running') return;
    rescan = 'running';
    redraw();
    refreshProfiles(menuHost, { rescan: true }).then(
      (list) => { profiles = list; groups = groupProfiles(list, recent); profilesError = null; rescan = groups.length ? 'idle' : 'none'; redraw(); },
      (err) => { rescan = 'err:' + (err?.message || err); redraw(); },
    );
  };
  const buildItems = () => {
    const items = [];
    if (roots.length > 1) {
      items.push({ header: any ? '在哪个目录（全部根目录）' : '在哪个仓库' });
      roots.forEach((p) => items.push({ label: name(p), sub: [app.git.get(p)?.branch || ws.roots.find((y) => y.path === p)?.git?.branch || '', checkoutNote(hints?.checkouts?.[p])].filter(Boolean).join(' · '), checked: p === chosen, keep: true,
        onClick: () => { chosen = p; checkCodexRules(ws.id, p, redraw, menuHost); redraw(); } }));
      items.push('-');
    }
    const go = (fn) => () => { if (!any && !cwd) ctxUi(ctx).lastRoot = chosen; saveUiNow(); fn(); };
    if (!agentsOnly) items.push({ label: '新建终端', icon: 'terminal', key: shortcutOf('newTerminal'), onClick: go(() => newTerminal(chosen)) });
    if (!agentsOnly) for (const d of PANE_TYPES.values()) if (d.addMenu && (!d.addMenu.enabled || d.addMenu.enabled())) items.push({ label: d.addMenu.label, logo: d.addMenu.logo(), key: d.addMenu.key?.() || undefined, onClick: () => d.addMenu.run() });
    if (!groups.length) {
      items.push({ header: 'Agent' });
      if (profiles === null && !profilesError) items.push({ label: '正在读取 Agent 列表…', disabled: true });
      else {
        // FT8-02: the empty state says what to do next.
        if (profiles === null) items.push({ label: `读取 Agent 列表失败：${profilesError?.message || profilesError}`, disabled: true });
        else items.push({ label: '添加 Agent CLI…', icon: 'plus', sub: '没有可用的 Agent CLI', title: 'CLI 装在非标准位置或只有包装脚本时，手动填它的命令',
          onClick: () => import('./add-cli.js').then((m) => m.addCliDialog()).then((list) => { if (list) openAddMenu(anchor, { any, agentsOnly }); }) });
        items.push({ label: '重新检测', icon: 'refresh', keep: true, title: '重新扫描 PATH 和包装脚本（刚装好 CLI 时用）',
          sub: rescan === 'running' ? '正在检测…' : rescan === 'none' ? '仍没有发现 Agent CLI' : rescan.startsWith('err:') ? `检测失败：${rescan.slice(4)}` : '',
          onClick: rescanProfiles });
      }
    }
    const here = hints?.checkouts?.[chosen] || [];
    const isolated = isolate && here.length > 0 && !any && taskRepos(ws).some((r) => r.path === chosen);
    const brief = taskBrief(ws, chosen);
    // One CLI row; 「再开一个」 is the same row under another label, so it
    // obeys the chosen permission level too (FT8-03).
    const agentRow = (p, label = cliLabel(p.name)) => {
      const plain = p.engine !== 'claude' && p.engine !== 'codex';
      const canLead = !plain;
      const lowBlocked = levelBlocked(p, level);
      const disabled = !p.available || (leader && !canLead) || !!lowBlocked;
      // A row's subtitle only says what changes the choice; where the CLI
      // came from is hover-only (OR-007).
      // FT21-01: load and speed only when nothing blocks the row; FT101-01's
      // web search note comes before them, the full wording in the title.
      const blocked = profileSubtitle(p, leader, level, webSearchHint(p, app.settings.webSearchHint, { short: true }));
      const search = webSearchHint(p, app.settings.webSearchHint);
      const load = cliLoad(hints?.clis?.[p.name]);
      const lead = leader && canLead;
      const prompt = [p.engine === 'codex' && attach && codexGap().length ? codexRulesPrompt(codexGap()) : '', withBrief ? briefPrompt(brief) : ''].filter(Boolean).join('\n\n');
      return { label, logo: cliLogo(p.name, p.engine), disabled,
        sub: blocked || load.sub, warn: !blocked && load.warn,
        title: !p.available ? `${cliLabel(p.name)} 在远程上不可用` : lowBlocked || [profileTitle(p, sourceLabel(p.source)), search, load.title].filter(Boolean).join(' · '),
        onClick: go(() => (isolated
          ? import('./tasks.js').then((m) => m.newTaskDialog(ws, { repos: [chosen], name: stampName('agent'), agent: { profile: p.name, leader: lead, autonomy: level, budget: launchBudget, ...(lead && p.engine === 'codex' && codexContext !== undefined ? { codexContext } : {}) } }))
          : newAgent(p.name, chosen, { leader: lead, autonomy: level, prompt, note: sameCheckoutNote(here), budget: launchBudget, ...(lead && p.engine === 'codex' && codexContext !== undefined ? { codexContext } : {}) }))) };
    };
    if (groups.length) {
      // FT33-01: another Agent already writes in this checkout. Off by
      // default and never a refusal: on, the launch goes through the new-task
      // dialog for this repository first.
      items.push('-');
      if (here.length && !any && taskRepos(ws).some((r) => r.path === chosen)) {
        items.push({ label: '在新工作树里启动', icon: 'worktree', checked: isolate, keep: true,
          sub: isolate ? '先建一个任务工作树，再在里面启动' : `${checkoutNote(here)} 在改`,
          title: here.map((u) => u.title || '未命名').join('、'),
          onClick: () => { isolate = !isolate; redraw(); } });
      }
      const lowered = level !== 'full';
      const full = levelOf('full').label;
      items.push({ label: '团队 Leader', icon: 'agents', checked: leader, keep: true, disabled: lowered, mark: newDot('cmd:newLeader'),
        sub: lowered ? `需要「${full}」` : leader ? '启动后拆分任务、分派给团队' : '普通 Agent，不注入分工提示',
        title: lowered ? `Leader 要用命令派发团队任务，只能以「${full}」启动` : '只对本次启动生效，不会改成以后新建 Agent 的默认',
        onClick: () => { leader = !leader; if (leader) newMarks.used('cmd:newLeader'); redraw(); } });
      if (leader && profiles?.some((p) => p.engine === 'codex' && p.available)) items.push({
        label: 'Codex LD 上下文选项…', sub: codexContext ? '本次已设置' : '继承默认', keep: true,
        title: '仅本次 Codex LD；恢复保留，不影响普通 Agent 或 worker',
        onClick: async () => {
          closeMenu('codex-context');
          const picked = await codexContextDialog({ initial: codexContext });
          if (!stillFocused({ hostID: menuHost, wsID: ws.id }) || cur() !== ctx) return;
          if (picked && Object.hasOwn(picked, 'codexContext')) codexContext = picked.codexContext;
          showMenu();
        },
      });
      if (brief) {
        items.push({ label: '附上任务说明', icon: 'file', checked: withBrief, checkbox: true, keep: true, sub: brief.sub,
          title: `只对本次启动生效。第一条消息：\n${briefPrompt(brief)}`,
          onClick: () => { withBrief = !withBrief; redraw(); } });
      }
      const now = levelOf(level);
      items.push({ label: '启动权限', icon: 'lock', keep: true, sub: `${now.label} · ${now.short}`,
        title: `${now.label}：${now.hint}。点开选更低的档，只对本次启动生效`,
        onClick: () => { levelsOpen = !levelsOpen; redraw(); } });
      if (levelsOpen) {
        for (const l of AUTONOMY) {
          items.push({ label: l.label, checked: l.id === level, keep: true, sub: l.short, title: l.hint,
            disabled: leader && l.id !== 'full',
            onClick: () => { level = l.id; levelsOpen = false; redraw(); } });
        }
      }
      // Budget guard for this launch: the same panel the card menu opens.
      // The menu closes while the panel is up; saving reopens it so the CLI
      // choice is still one click away.
      items.push({ label: '预算提醒', icon: 'bell', sub: launchBudgetSummary(launchBudget), keep: true,
        title: '超过设置的时间、Token 或估算费用时提醒一次；只提醒，不停止 Agent',
        onClick: () => {
          closeMenu('budget');
          openBudgetPanel({ hostID: menuHost, initial: launchBudget, title: '新 Agent', anchor,
            onSaved: (b) => {
              launchBudget = b && (b.minutes > 0 || b.tokens > 0 || b.cost > 0) ? b : null;
              toast(launchBudget ? `这次启动的预算提醒：${launchBudgetSummary(launchBudget)}` : '这次启动不设预算提醒');
              if (stillFocused({ hostID: menuHost, wsID: ws.id }) && cur() === ctx) showMenu();
            } });
        } });
      // FT43-01: the last CLI started from any group, one Enter away; the
      // groups below keep their own order.
      const again = lastCLI(profiles || [], recent);
      if (again) items.push({ ...agentRow(again, `再开一个 ${cliLabel(again.name)}`), again: true });
    }
    for (const g of groups) {
      items.push({ header: g.header });
      for (const p of g.items) items.push(agentRow(p));
    }
    if (codexGap().length && groups.some((g) => g.items.some((p) => p.engine === 'codex'))) {
      items.push('-', { header: CODEX_RULES_NOTE }, { label: '启动 Codex 时附上 CLAUDE.md', checked: attach, checkbox: true, keep: true,
        title: `${CODEX_RULES_NOTE}（它只读 AGENTS.md）。勾选后，从这里启动的 Codex 第一条消息请它先读：\n${codexGap().join('\n')}`,
        onClick: () => { attach = !attach; redraw(); } });
    }
    // CLI-9: a CLI detection did not recognise is one step away. Shown once
    // the catalog answered, not while it loads or failed; an empty catalog
    // already offers 「添加 Agent CLI…」 (FT8-02), so the same dialog is not
    // listed twice.
    if (profiles !== null && groups.length) {
      items.push('-');
      if (groups.some(canSwitchGroup)) items.push({
        id: 'switchProfile', label: '切换默认 CLI…', keep: true,
        title: '选择新 Agent 使用的 CLI，也可以将现有会话切换过去',
        onClick: () => bus.emit('run', 'switchProfile'),
      });
      items.push({ label: '没找到？添加 CLI…', icon: 'plus', title: 'PATH 里有但没被认出的 Agent CLI：手动添加，以后 ＋ 菜单就有它',
        onClick: () => { closeMenu(); void import('./add-cli.js').then((m) => m.addCliDialog()); } });
    }
    if (!agentsOnly && extras.length) items.push('-', ...extras);
    return items;
  };
  // What the open menu shows. Comparing avoids touching the DOM when neither
  // refresh changed anything.
  const signature = () => JSON.stringify([
    chosen, leader, codexContext, isolate, rescan, level, levelsOpen, attach, codexGap(), withBrief, // the menu's own radio/checkbox state
    taskBrief(ws, chosen)?.body || '',
    hints,
    profiles === null,
    profilesError?.message || '',
    groups.map((g) => [g.header, g.items.map((p) => [p.name, !!p.available, p.version || '', p.path || p.command || '', p.engine || '', p.fixedPermission || '', webSearchHint(p, app.settings.webSearchHint)])]),
    extras.map((x) => (x && (x.label || x.header)) || '-'),
  ]);
  let menu = null;
  let shown = '';
  let shownExtras = null;
  // FT43-01 cold focus: with no cached catalog the first paint has no Agent
  // rows (a loading row), so the keyboard lands on the menu itself or the
  // first non-Agent item. When the catalog answers it inserts the 「再开一个」
  // anchor; move the focus there once — unless the user already moved it
  // (a key or a click/pointer in the menu), in which case their choice is
  // never stolen. A warm first paint already contains the anchor, so this
  // does nothing (contextMenu's focusIndex opened on it).
  let menuHadAgain = false;
  let userMovedFocus = false;
  // The menu's own state (root choice, Leader) is updated in place: the same
  // menu element, the same focused button.
  const redraw = () => {
    if (!menu?.isConnected) return; // the user closed it: never reopen
    const sig = signature();
    // A fresh provider batch also replaces executable closures, even when
    // every label (or every visible field) is unchanged.
    if (sig === shown && extras === shownExtras) return;
    shown = sig;
    shownExtras = extras;
    const items = buildItems();
    menu._setItems(items);
    const again = items.find((it) => it !== '-' && !it.header && !it.disabled && it.again);
    if (again && !menuHadAgain && !userMovedFocus) {
      const btn = [...menu.querySelectorAll('[role^="menuitem"]:not([aria-disabled])')].find((b) => b.dataset.itemLabel === again.label);
      btn?.focus({ preventScroll: true });
    }
    menuHadAgain = menuHadAgain || !!again;
  };
  // The menu opens on 「再开一个」 when there is one, else on the chosen
  // repository. focusIndex counts enabled buttons.
  const firstFocus = (items) => {
    const again = items.filter((it) => it !== '-' && !it.header && !it.disabled).findIndex((it) => it.again);
    if (again >= 0) return again;
    return roots.length > 1 ? Math.max(0, roots.indexOf(chosen)) : 0;
  };
  const showMenu = () => {
    const first = buildItems();
    menu = contextMenu(r.left, r.bottom + 4, first, { wide: true, anchor: anchor?.classList?.contains('tab-new') ? anchor : null, label: '新建', focusIndex: firstFocus(first) });
    shown = signature();
    shownExtras = extras;
    menuHadAgain = first.some((it) => it !== '-' && !it.header && !it.disabled && it.again);
    menu.addEventListener('keydown', () => { userMovedFocus = true; }, true);
    menu.addEventListener('pointerdown', () => { userMovedFocus = true; }, true);
  };
  showMenu();
  // Both refreshes start now and update the open menu as each settles; neither
  // waits for the other (F5).
  if (!agentsOnly) {
    (async () => {
      const out = [];
      let loaded = false;
      for (const provider of addMenuProviders) {
        try {
          const rows = await provider({ ws, ctx });
          if (Array.isArray(rows)) { out.push(...rows); loaded = true; }
        } catch (e) {
          // Keep the rows painted from the snapshot rather than removing a
          // working feature on a transient read failure.
          console.warn('add menu provider', e);
        }
      }
      if (loaded) { extras = out; redraw(); }
    })();
  }
  checkCodexRules(ws.id, chosen, redraw, menuHost);
  refreshProfiles(menuHost).then(
    (list) => { if (!hostFocused(menuHost)) return; profiles = list; groups = groupProfiles(list, recent); profilesError = null; redraw(); },
    (err) => { if (!hostFocused(menuHost)) return; profilesError = err; redraw(); },
  );
  if (ws?.id) hostApi.launchHints(ws.id).then((x) => { hints = x; redraw(); }, () => { /* hints are extra; the rows stay as they are */ });
  return true;
}
export const closeAddMenu = closeMenu;

// FT66-02: the current workspace's panes offering 「重新连接」, for the
// sidebar's 「N 个 ssh 已断开 · 全部重连」.
export function sshDrops() {
  return [...panes.values()].filter((p) => p.kind === 'terminal' && p.sshShown && p.info?.ws === app.wsId).map((p) => ({ id: p.id, host: p.sshShown.host }));
}
// BG145-01: every command that will run is listed and confirmed first.
export async function reconnectAllSsh() {
  const list = [...panes.values()].filter((p) => p.kind === 'terminal' && p.sshShown && p.info?.ws === app.wsId).map((p) => ({ p, shown: p.sshShown }));
  if (!list.length) return;
  const ok = await modal({
    title: `全部重连 ${list.length} 个 ssh？`, center: true,
    body: h('div', h('p', '将在各自窗格的本地 shell 里执行：'),
      h('ul.ssh-reconnect-list', ...list.map(({ p, shown }) => h('li', h('span.ssh-reconnect-where', p.label()), h('code', shown.line))))),
    buttons: [{ label: '取消', value: false }, { label: '全部重连', value: true, primary: true }],
  }).then((v) => v === true);
  if (!ok) return;
  for (const { p, shown } of list) if (panes.get(p.key) === p) await p.reconnectSsh(shown.key);
}

// FT77-03: per root, the CLAUDE.md files a Codex started there would not
// read, as loomd last answered; asked again each time a menu shows the root.
const codexRulesOf = new HostScopedMap();
function checkCodexRules(wsId, root, done, hostID = activeHostID()) {
  const rules = codexRulesOf.bound(hostID);
  apiFor(hostID).codexRules(wsId, root).then((r) => {
    const files = Array.isArray(r?.files) ? r.files : [];
    if (JSON.stringify(files) === JSON.stringify(rules.get(root) || [])) return;
    rules.set(root, files);
    if (hostFocused(hostID)) done();
  }, () => {}); // a hint only: a failed read shows no row, the launch is unchanged
}

// ---------- linkage targets ----------
// A file drop keeps the identity it started with, including a native rebind
// and navigation away/back to equal host/workspace/context IDs.
let dropContextGeneration = 0;
for (const event of ['host', 'workspace', 'context']) bus.on(event, () => { dropContextGeneration++; });
function validUnmanagedDropIdentity(id, engine, session) {
  return !!id && !id.run && !!engine && !!session
    && id.engine === engine && id.session === session
    && Number.isInteger(id.pid) && id.pid > 0
    && typeof id.start === 'string' && id.start !== ''
    && typeof id.started === 'string' && id.started !== ''
    && !id.started.startsWith('0001-01-01');
}
function unmanagedTargetIdentity(p, engine, session) {
  const observed = p.info.unmanaged?.session;
  if (observed?.engine === engine && validUnmanagedDropIdentity(observed.identity, engine, session)) return observed.identity;
  const chatIdentity = p.chat?.identity;
  return validUnmanagedDropIdentity(chatIdentity, engine, session) ? chatIdentity : null;
}
function sameDropIdentity(a, b) {
  return !!a && !!b
    && (a.run || '') === (b.run || '')
    && a.engine === b.engine
    && a.session === b.session
    && a.pid === b.pid
    && a.start === b.start
    && a.started === b.started;
}
export function captureDropTarget(p) {
  const hostID = p.hostID, ws = p.ws, terminal = p.id, ctx = p.ctx, term = p.term;
  const pageWS = app.wsId; // a floating pane may belong to another workspace
  const generation = dropContextGeneration;
  const run = p.agent?.run || '', engine = p.agent?.engine || p.info.unmanaged?.engine || '';
  const session = p.agent?.session || p.info.unmanaged?.session?.id || '';
  const unmanagedIdentity = !run ? unmanagedTargetIdentity(p, engine, session) : null;
  const target = run && session ? { run, engine, session }
    : unmanagedIdentity ? { ...unmanagedIdentity } : null;
  const valid = () => generation === dropContextGeneration && activeHostID() === hostID && app.wsId === pageWS && p.ws === ws
    && paneOf(terminal, hostID) === p && !p.released && p.term === term && p.ctx === ctx && p.info.alive !== false
    && (p.agent?.run || '') === run && (p.agent?.engine || p.info.unmanaged?.engine || '') === engine
    && (p.agent?.session || p.info.unmanaged?.session?.id || '') === session
    && (!!run || !unmanagedIdentity || sameDropIdentity(unmanagedTargetIdentity(p, engine, session), unmanagedIdentity));
  return { hostID, ws, terminal, run, target, valid, agent: !!p.isAgentPane, cwd: (!p.agent && p.info.unmanaged?.cwd) || p.info.cwdNow || p.info.cwd };
}
// Text the page writes on its own (a dropped path, a command into a terminal
// it just created), never over the socket: the socket carries what the user
// types. loomd refuses it for an Agent terminal (D69, BG196-03); messages to an
// Agent go through delivery.js deliver(), queued and checked against dialogs.
export async function writeTo(termId, data, hostID = activeHostID(), valid = () => true) {
  const hostApi = apiFor(hostID);
  return orderedWrite(termId, (signal) => valid() ? hostApi.terminalWrite(termId, data, { signal }) : false, undefined, hostID);
}
// Type a quick command into an existing terminal, Enter as a second write
// when submit. Over HTTP, never the socket: loomd checks every write against
// the Agent CLI in the terminal (BG20-03) and waits before the Enter (ED-1).
// opts: {attempt, waitLink} for a whole command (FT37-01, api.js req).
// Any failure, a refusal of loomd's guard included, is toasted here.
export async function quickTo(termId, data, submit, { hostID = activeHostID(), ...opts } = {}) {
  const hostApi = apiFor(hostID);
  return orderedWrite(termId, (signal) => hostApi.terminalQuick(termId, data, submit, { ...opts, signal }), undefined, hostID);
}
// quickSend is quickTo for a caller that explains loomd's guard refusals
// itself (quick commands, FT142-02 / BG205-01): those come back with their
// code and loomd's message, untoasted; other failures are toasted as usual.
// valid is an optional caller lifetime check at dequeue and dispatch, not a
// host policy for ordinary writes. Other opts as quickTo's. → {ok, code, message, cancelled?}
export async function quickSend(termId, data, submit, { hostID = activeHostID(), valid = () => true, onDispatch = null, ...opts } = {}) {
  const hostApi = apiFor(hostID);
  let refused = null, cancelled = false;
  const ok = await orderedWrite(termId, (signal) => {
    if (!valid()) { cancelled = true; refused = { notSent: true }; return false; }
    return hostApi.terminalQuick(termId, data, submit, { ...opts, signal, onDispatch: () => {
      if (!valid()) {
        cancelled = true;
        throw Object.assign(new Error('选择已过期，没有发送'), { notSent: true });
      }
      onDispatch?.();
    } });
  }, (e) => {
    const code = e.code || e.body?.code || '';
    refused = { code, status: e.status, message: e.message, notSent: !!e.notSent, unknown: !e.notSent };
    return cancelled || !!code || refused.unknown;
  }, hostID);
  return { ok, unknown: !!refused?.unknown, notSent: !!refused?.notSent, status: refused?.status, code: refused?.code || '', message: refused?.message || '', ...(cancelled ? { cancelled: true } : {}) };
}
// One HTTP-only write in the pane's input order: behind the keys it still has
// queued, ahead of the ones typed after it (BG1-13). loomd takes these under
// its per-terminal submit lock, so they get the ordinary request timeout.
// handled(e) true: the caller reports that failure, no toast here.
function orderedWrite(termId, call, handled = () => false, hostID = activeHostID()) {
  const send = async (signal) => {
    try { return (await call(signal)) !== false; }
    catch (e) {
      if (handled(e)) return false;
      if (signal?.aborted) toast('写入终端超时，可能没有送达；请检查后再试', 'err');
      else toastError('写入终端失败：', e);
      return false;
    }
  };
  const p = paneOf(termId, hostID);
  return p ? p.inputQueue().run(send, REQUEST_TIMEOUT_MS) : send(null);
}
// Put a non-terminal pane (leaf {k, id}) into a context: split next to pane
// `nextTo`, or as a new tab. Without `focus` the keyboard focus stays where it
// was (rebuilding the tab view would otherwise blur the focused terminal).
// `share` is the part of the split the new pane gets (an even split by default).
export function addPane(leaf, { ctx = cur(), nextTo = null, dir = 'h', share = 0.5, focus = true, edge = '' } = {}) {
  const def = PANE_TYPES.get(leaf.k);
  if (!def || !ctx) return null;
  const c = ctxUi(ctx);
  let tab = nextTo ? tabOf(ctx, nextTo) : null;
  const docked = tab && edge ? dockTree(tab.tree, nextTo, leaf, edge, paneKey) : null;
  if (tab && edge && !docked) return null;
  const p = panes.get(paneKey(leaf)) || def.create(leaf, ctx);
  if (!p) return null;
  panes.set(p.key, p);
  const prev = document.activeElement;
  if (tab) {
    const at = leaves(tab.tree).find((l) => paneKey(l) === nextTo);
    tab.tree = docked || replaceLeaf(tab.tree, nextTo, { d: dir, r: 1 - share, a: at, b: leaf });
    if (focus) { tab.focus = p.key; c.active = tab.id; }
  } else {
    tab = { id: `tab-${leaf.k}-${leaf.id}`, tree: leaf, focus: p.key };
    c.tabs.push(tab);
    if (focus || !c.active) c.active = tab.id;
  }
  saveUiNow();
  renderContext(ctx, [tab]);
  if (focus && ctx === cur()) {
    if (typeof document !== 'undefined' && (!!document.getElementById?.('main')?.classList?.contains?.('settings-active') || !!(document.getElementById?.('overview') && !document.getElementById('overview').hidden))) bus.emit('reveal-center');
    focusNextFrame(() => p.focus(), { valid: () => !!p.el?.isConnected && p.ctx === cur() && T()?.active === tab.id });
  }
  else if (prev && prev !== document.activeElement && document.contains(prev)) prev.focus();
  bus.emit('terminals-changed', { terminalListChanged: p.kind === 'terminal' });
  return p;
}
// Move one pane of a split into its own top-level tab without changing its
// session. Shared by terminal pairing; browser activity never calls this.
export function separatePaneTab(key) {
  const p = panes.get(key), tab = p && tabOf(p.ctx, key);
  if (!tab || tab.tree.k) return false;
  const leaf = leaves(tab.tree).find((l) => paneKey(l) === key), sourceTree = tab.tree;
  tab.tree = removeEven(tab.tree, key);
  if (tab.focus === key) tab.focus = leafKeys(tab.tree)[0];
  ctxUi(p.ctx).tabs.push({ id: freshTabId(ctxUi(p.ctx), `tab-${leaf.k}-${leaf.id}`), tree: leaf, focus: key });
  noteDetachedBrowsers([sourceTree], ctxUi(p.ctx).tabs);
  saveUiNow();
  renderContext(p.ctx);
  return true;
}
// Show a terminal created elsewhere (a fork, v1.20): next to terminal
// `nextTo` split right or down, or as a new tab of its context. Without
// `focus` the keyboard focus stays where it was. A terminal already shown
// keeps its placement; `focus` reveals its existing tab.
export function adoptTerminal(info, { nextTo = null, placement = 'right', focus = false } = {}) {
  info = withHost(info);
  const key = termKey(info.id);
  const existing = panes.get(key);
  if (existing && (isFloating(existing) || tabOf(existing.ctx, key))) {
    if (focus) revealPane(key, { focus });
    return existing;
  }
  const src = nextTo ? (panes.get(nextTo) || panes.get(termKey(nextTo))) : null;
  const ctx = src?.ctx || (info.context && contextExists(app.ws, info.context) ? info.context : contextOf(app.ws, info.cwd) || cur());
  if (!ctx) return null;
  app.terms.set(info.id, info);
  termCtx.set(info.id, ctx);
  // A saved tab can outlive its view. Reattach in its original slot rather
  // than adding a second tab; an orphaned view is reused by addPane below.
  if (tabOf(ctx, key)) {
    const pane = existing || PANE_TYPES.get('terminal').create({ k: 'terminal', id: info.id });
    if (!pane) return null;
    panes.set(key, pane);
    if (focus) revealPane(key, { focus });
    return pane;
  }
  const split = placement !== 'tab' && src && tabOf(ctx, src.key);
  const edge = ({ left: 'left', right: 'right', top: 'top', bottom: 'bottom', down: 'bottom' })[placement] || 'right';
  return addPane({ k: 'terminal', id: info.id }, { ctx, nextTo: split ? src.key : null, dir: placement === 'down' ? 'v' : 'h', edge: split ? edge : '', focus });
}
// Reuse existing panes and tab moves; neither terminal is restarted or cloned.
export function pairTerminals(authorID, reviewerID) {
  const author = panes.get(termKey(authorID)), reviewer = panes.get(termKey(reviewerID));
  if (!author || !reviewer || author.ctx !== reviewer.ctx || author.ws !== reviewer.ws) return false;
  const ctx = author.ctx, c = ctxUi(ctx);
  const existing = tabOf(ctx, author.key);
  if (existing === tabOf(ctx, reviewer.key) && existing?.tree?.d === 'h' && existing.tree.a?.id === authorID && existing.tree.b?.id === reviewerID) return true;
  const prev = document.activeElement;
  separatePaneTab(author.key);
  const into = tabOf(ctx, author.key), from = tabOf(ctx, reviewer.key);
  const m = movePane(c.tabs, reviewer.key, { kind: 'pane', tabId: into.id, key: author.key, edge: 'right' }, { keyOf: paneKey, remove: removeEven, newTab: newPaneTab(c) });
  if (!m) return false;
  for (const t of [into, from]) stopBroadcast(t, { message: '对抗审阅使用独立输入，广播已停止' });
  c.tabs.splice(0, c.tabs.length, ...m.tabs);
  if (c.active === from?.id) c.active = into.id;
  saveUiNow();
  renderContext(ctx);
  if (prev?.isConnected && prev !== document.activeElement) prev.focus();
  return true;
}
// Show the tab holding pane `key` in its context (switching context if needed).
export function revealPane(key, { focus = false, intent, valid = () => true } = {}) {
  if (intent && !intent() || !valid()) return false;
  if (floating?.pane?.hostID === activeHostID() && floating.pane.key === key) return floating.show();
  const p = panes.get(key);
  if (!p) return false;
  if (p.ctx !== cur()) bus.emit('want-context', p.ctx, { intent });
  const tab = tabOf(p.ctx, key);
  if (!tab) return false;
  if (focus) {
    if (typeof document !== 'undefined' && (!!document.getElementById?.('main')?.classList?.contains?.('settings-active') || !!(document.getElementById?.('overview') && !document.getElementById('overview').hidden))) bus.emit('reveal-center');
    tab.focus = key;
  }
  activate(tab.id);
  if (focus) focusNextFrame(() => p.focus(), { valid: () => (!intent || intent()) && valid() && !!p.el?.isConnected && p.ctx === cur() && T()?.active === tab.id });
  return true;
}
export const tabOfPane = (key) => { const p = panes.get(key); return p ? tabOf(p.ctx, key) || null : null; };
export function refreshPaneHead(key) {
  const tab = tabOfPane(key);
  if (tab) dedupeHeads(tab);
}
export const leafKeysOf = (tab) => leafKeys(tab?.tree);
export { split as splitPane, closePane, onFocus as notePaneFocus, renderTabs as refreshTabs };
export function revealVisibleChats() {
  if (pendingNewTab?.selected && pendingNewTab.ctx === cur()) return;
  const t = activeTab();
  const zk = t && zoomKey(t);
  for (const p of tabPanes(t)) {
    if (!p || isFloating(p) || (zk && p.key !== zk)) continue;
    if (p._updateDirty) { p._updateDirty = false; p.update?.(); }
    if (!p.chat || p.chat.disposed) continue;
    p.chat.onReveal?.();
  }
}
export function refitAll() { for (const p of visiblePanes()) p.refit?.(); }
export function endResizeDrag() { resizeGate.dragEnded(); }
// TM-04: PTY resizes wait for the end of a drag / window resize (ptyresize.js).
window.addEventListener('resize', () => resizeGate.windowResized());
// Bubble phase: the divider's own pointerup (dragSash, main.js dragColumn) has
// already cleared body.dragging when this runs.
for (const ev of ['pointerup', 'pointercancel', 'lostpointercapture']) document.addEventListener(ev, () => resizeGate.dragEnded());
// The view the user returns to re-claims the shared PTY size. Without this a
// window that was refitted while another view owned the terminal would stay
// at the other view's grid until its layout happened to change.
function reclaimDisplay() {
  windowFocus++;
  // A different window may have reported its palette while this one was away.
  for (const p of shownPanes()) { p.sendDisplay(true); p.sendViewerReady?.(); }
  refitAll();
}
window.addEventListener('focus', () => { reclaimDisplay(); if (typeof refreshAgentState === 'function') refreshAgentState(); });
document.addEventListener('visibilitychange', () => {
  if (document.visibilityState === 'visible') {
    for (const p of shownPanes()) p.reattachWebgl?.();
    reclaimDisplay();
    if (typeof refreshAgentState === 'function') refreshAgentState();
  } else {
    switchTimings.hidden();
    for (const p of [...webglPool.panes.values()]) p.dropWebgl?.();
  }
});
// The Mac shell reports whether its window is key (NativeBridge.windowFocus).
// A window that is active but whose WKWebView lost the first responder to a
// native pane never fires a DOM focus event, so this transition is what
// retries the refit the native pane's own layout change could not claim.
window.addEventListener('loom:native', (e) => {
  if (e.detail?.type !== 'windowFocus') return;
  const key = e.detail.key === true;
  if (nativeWindowKey === key) return;
  nativeWindowKey = key;
  if (key) { reclaimDisplay(); if (typeof refreshAgentState === 'function') refreshAgentState(); }
});
// Force WebContent + xterm WebGL/DOM renderers to commit a fresh RemoteLayerTree
// frame when a long-occluded macOS WKWebView becomes visible again (including
// Mission Control / Show Desktop while unfocused) before hiding the native cover.
let repaintSentinel = null;
let repaintPhase = false;
let cancelActiveRepaint = null;
if (typeof window !== 'undefined') {
  window.__loomRepaintSurface = (timeoutMs = 1500) => {
    if (cancelActiveRepaint) {
      const prevCancel = cancelActiveRepaint;
      cancelActiveRepaint = null;
      prevCancel();
    }
    termBatch.flushAll();
    const shown = typeof shownPanes === 'function' ? shownPanes() : viewPanes();
    for (const p of shown) {
      if (!p?.term || p.released) continue;
      p.reattachWebgl?.();
      const render = p.term._core?._renderService;
      if (p.term.rows > 0 && typeof render?._renderRows === 'function') {
        try { render._renderRows(0, p.term.rows - 1); } catch {}
      }
      try { p.term.refresh(0, Math.max(0, p.term.rows - 1)); } catch {}
    }
    if (typeof document !== 'undefined' && document.body) {
      if (!repaintSentinel || !repaintSentinel.isConnected) {
        repaintSentinel = document.createElement('div');
        repaintSentinel.setAttribute('aria-hidden', 'true');
        repaintSentinel.style.cssText = 'position:fixed;inset:0;pointer-events:none;z-index:2147483647;background:transparent';
        // native-overlay-exempt: transparent full-viewport paint-invalidation helper
        document.body.appendChild(repaintSentinel);
      }
      // Alternate between two >=1/255 alpha values so 8-bit sRGB quantization
      // preserves a non-transparent fill and back-to-back calls differ.
      repaintPhase = !repaintPhase;
      repaintSentinel.style.backgroundColor = repaintPhase ? 'rgba(0,0,0,0.004)' : 'rgba(0,0,0,0.008)';
    }
    if (typeof requestAnimationFrame !== 'function') {
      if (repaintSentinel) repaintSentinel.style.backgroundColor = 'transparent';
      return Promise.resolve(true);
    }
    return new Promise((resolve) => {
      let done = false;
      let raf1 = 0, raf2 = 0, raf3 = 0, timer = 0;
      const finish = (ok, resetSentinel = true) => {
        if (done) return;
        done = true;
        if (timer && typeof clearTimeout === 'function') clearTimeout(timer);
        if (raf1 && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(raf1);
        if (raf2 && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(raf2);
        if (raf3 && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(raf3);
        timer = 0; raf1 = 0; raf2 = 0; raf3 = 0;
        if (cancelActiveRepaint === supersede) cancelActiveRepaint = null;
        if (resetSentinel && repaintSentinel) repaintSentinel.style.backgroundColor = 'transparent';
        resolve(ok);
      };
      const supersede = () => finish(false, false);
      cancelActiveRepaint = supersede;
      if (typeof setTimeout === 'function') {
        timer = setTimeout(() => finish(false, true), Math.max(50, Number(timeoutMs) || 1500));
      }
      raf1 = requestAnimationFrame(() => {
        raf1 = 0;
        if (done) return;
        raf2 = requestAnimationFrame(() => {
          raf2 = 0;
          if (done) return;
          if (repaintSentinel) repaintSentinel.style.backgroundColor = 'transparent';
          raf3 = requestAnimationFrame(() => {
            raf3 = 0;
            finish(true, true);
          });
        });
      });
    });
  };
}
// The font size setting `px` plus this window's zoom (FT38-03).
export function setFontSize(px = app.settings.termFont) {
  const size = clampFont(px + fontZoom);
  const targets = typeof shownPanes === 'function' ? shownPanes() : viewPanes();
  for (const p of targets) { if (p.term && p.term.options.fontSize !== size) { p.term.options.fontSize = size; p.refit(); } }
}
// FT38-03: change the zoom (dir +1/-1, 0 resets; or an absolute size from a
// pinch) and show it in `pane` for a moment. A key press is one step and
// resizes the PTY at once; a pinch is continuous, so its PTY resize waits for
// the gesture to settle like a window resize (ptyresize.js). Holding a single
// step would leave the shell at the old width while xterm already wrapped at
// the new one: output in that window lost its wrapped row to readline's
// SIGWINCH redraw.
export function zoomTerminals(dir, pane = focusedPane(), size = null) {
  const set = app.settings.termFont;
  const next = size === null ? zoomStep(set, fontZoom, dir) : clampFont(size) - set;
  if (next !== fontZoom) { if (size !== null) resizeGate.windowResized(); fontZoom = next; setFontSize(set); }
  if (pane?.kind === 'terminal') pane.showHint(zoomHint(set, fontZoom));
  return true;
}
// The keyboard is in a terminal pane (its xterm or its Agent composer).
export function keyboardInTerminal() {
  const p = visibleFocusedPane();
  return p?.kind === 'terminal' && !!p.term && p.el.contains(document.activeElement) ? p : null;
}
export const terminalFontSize = termFontSize;
export const allPanes = () => [...panes.values()];
bus.on('settings', (s) => {
  const view = viewPanes();
  const shown = typeof shownPanes === 'function' ? shownPanes() : view;
  // Parked workspaces/hosts keep receiving output in the pool after leaving
  // the view map. Trim those buffers too; a returning tab reuses its xterm.
  // The view also contains task process panes, which are outside the pool.
  for (const p of new Set([...pool.panes.values(), ...view])) {
    if (p.term && p.term.options.scrollback !== s.termScrollback) p.term.options.scrollback = s.termScrollback;
  }
  let family;
  // Scope layout-triggering font/lineHeight updates to visible panes; hidden
  // tabs/contexts pick them up lazily in syncFont() on reveal.
  for (const p of shown) {
    if (!p.term) continue;
    let changed = false;
    if (p.term.options.lineHeight !== s.termLineHeight) { p.term.options.lineHeight = s.termLineHeight; changed = true; }
    if (family === undefined) family = fontFamilyFor(s.termFontFamily);
    if (p.term.options.fontFamily !== family) { p.term.options.fontFamily = family; changed = true; }
    if (changed) { p._gridCache = null; p.fit?.clearPaddingCache?.(); p.refit(); }
  }
  let optMeta, contrast, sr;
  for (const p of view) {
    if (!p.term) continue;
    if (optMeta === undefined) { optMeta = optionIsMeta(); contrast = minContrast(); sr = screenReader(); }
    if (p.term.options.macOptionIsMeta !== optMeta) p.term.options.macOptionIsMeta = optMeta;
    if (p.term.options.minimumContrastRatio !== contrast) p.term.options.minimumContrastRatio = contrast;
    if (p.term.options.screenReaderMode !== sr) p.term.options.screenReaderMode = sr;
  }
  // 快捷键改派后，小 × 的悬停提示要显示新的「关闭窗格」快捷键。
  const title = paneCloseTitle();
  for (const btn of document.querySelectorAll(PANE_CLOSE_SEL)) btn.title = title;
});
export const termPool = pool; // e2e and settings: budget, live instances
export const termWebglPool = webglPool;
// MAC-11: the Mac shell forwards macOS memory pressure. Hidden terminals
// beyond the lowered budget give back their xterm (their output stays in
// ptyd and replays when shown); the budget returns at "normal", and switching
// performanceMode immediately re-applies live TermPool & WebGL budgets.
let lastPressureLevel = 'normal';
function applyPoolBudgets(level = lastPressureLevel, { log = false } = {}) {
  const mode = app.settings.performanceMode;
  const before = pool.live().length;
  const shownList = shownPanes();
  const shown = shownList.length;
  pool.setMax(pressureBudget(level, { mode, shown }));
  webglPool.setMax(webglPressureBudget(level, { mode, shown }));
  if (level !== 'normal' && webglPool.panes?.size) {
    const shownSet = new Set(shownList);
    for (const p of [...webglPool.panes.values()]) {
      if (!shownSet.has(p) && typeof p?.dropWebgl === 'function') p.dropWebgl();
    }
  }
  if (log && level !== 'normal') console.info(`memory pressure ${level} (${mode}): xterm budget ${pool.max}, webgl budget ${webglPool.max}, released ${Math.max(0, before - pool.live().length)}`);
}
bus.on('performance-mode', () => applyPoolBudgets());
bus.on('settings', () => applyPoolBudgets());
window.addEventListener('loom:native', (e) => {
  if (e.detail?.type !== 'memoryPressure') return;
  const level = e.detail.level;
  if (!['normal', 'warning', 'critical'].includes(level)) return;
  lastPressureLevel = level;
  applyPoolBudgets(level, { log: true });
});
// A rename of a hand-started CLI made in another window. It arrives on the
// existing Agent event push, so this window's tab and sidebar apply the same
// server-resolved title (and pin state) without polling.
export function applyTerminalTitle(hostID, id, title, pinned) {
  const focused = hostFocused(hostID);
  const info = focused ? app.terms.get(id) : null;
  if (info) {
    info.title = title;
    if (typeof pinned === 'boolean') info.pinned = pinned;
  }
  const p = floating?.pane && sameHostID(floating.pane.hostID, hostID) && floating.pane.id === id
    ? floating.pane
    : (focused ? panes.get(termKey(id)) : null);
  if (p) {
    // Title observations supersede the pending GET just like complete ones.
    p.wsTitle = null;
    p.refreshing?.abort();
    p.refreshing = null;
    p.info.title = title;
    if (typeof pinned === 'boolean') p.info.pinned = pinned;
    p.update();
    if (isFloating(p)) floating.paint();
    if (focused) renderTabs();
  }
  bus.emit('terminal-title', { hostID, id, title, pinned });
}
// A git status answer can start or end a pane's operation badge.
bus.on('git', () => {
  const dedupeTabs = new Set();
  for (const p of panes.values()) {
    if (p.kind !== 'terminal' || !p.gitOpEl || !p.updateGitOp()) continue;
    const view = p.el.closest('.term-tabview');
    if (view?._tab) dedupeTabs.add(view._tab);
  }
  for (const tab of dedupeTabs) dedupeHeads(tab);
});
bus.on('term-scheme', () => {
  for (const p of viewPanes()) { p.fit?.clearPaddingCache?.(); }
  for (const p of shownPanes()) p.sendDisplay();
});
bus.on('terminal-renamed', (m) => { if (hostFocused(m.hostID)) applyTerminalTitle(m.hostID, m.terminal, m.title, m.pinned); });
bus.on('file-dirty', () => renderTabs());
const syncLiveChatFeeds = () => queueMicrotask(() => { for (const p of viewPanes()) if (p.chat?.canPoll?.()) p.chat.syncChatFeed?.(p.chat); });
bus.on('host', syncLiveChatFeeds);
bus.on('caps', syncLiveChatFeeds);
export const paneOf = (termId, hostID = activeHostID()) => floating?.pane && sameHostID(floating.pane.hostID, hostID) && floating.pane.id === termId ? floating.pane : panes.bound(hostID).get(termKey(termId));
