import { scheduledText, scheduledChip } from './agent-wakes.js';
import { terminalContinueText } from './terminal-continue-model.js';
// Project → Workspace → Agent navigation. Root/task contexts retain their
// identities and are available on demand in the directory picker and Cmd+K.
import { h, icon, asset, $$, bus, store, isMac, cliLabel, cliLogo, debounce, soon, stamp, patchChildren, timeTag, basename } from './util.js';
import { fullText, whenText } from './time-text.js';
import { apiFor, ApiError } from './api.js';
import { app, saveUiNow, refreshProjectViews, focusRef, stillFocused, hostFocused, isFocusedWs, stampHost, whileRemovingRoots } from './state.js';
import { activeHostID, HostScopedMap, pageHostID, sameHostID } from './host-client.js';
import { beginNavigation, navigationIntent } from './navigation.js';
import { hostViews, hostView, catalogOf, catalogIssue, hostAction, retryCatalog, appendCatalog, noteCatalog, loadCatalog } from './hosts.js';
import { ageText, stateText } from './hosts-model.js';
import { authFailed } from './host-auth.js';
import { inNativeShell } from './bridge.js';
import { activeSlot, storageSlot } from './host-storage.js';
import { buildTree, rootKey, allContexts, searchContexts, focusPaths, focusFilter as treeFocus, contextDetail, repoHintFolders, repoHintText, directoryRows, switcherContexts, switcherKey, CTX_MRU_KEY } from './contexts.js';
import { modal, pickFolder, contextMenu, confirmDialog, toast, promptDialog, toastError } from './ui.js';
import { agentsByContext, renameAgentDialog, syncBackgroundHostAgents } from './agents.js';
import { writeClipboard } from './clipboard.js';
import { openPlan } from './agentplan.js';
import { showError } from './error-detail.js';
import { gitOpBadge } from './git-op.js';
import { opsOf, opText } from './git-op-model.js';
import { sparseRoots, sparseLabel, sparseTitle } from './sparse-model.js';
import { planOf, chipLabel, chipText } from './agentplan-model.js';
import { continueChip } from './agentcontinue.js';
import { contextsWithTerminals, statusEl, focusTerminal, openTerminal, terminalFocusPending, currentTerminalId, closeTerminal, queueNoteOf, sshDrops, reconnectAllSsh, workspaceSettling, paneOf, startRowDrag, rowDragEnded, recordClosedTerminals, showOnPress, applyTerminalTitle } from './terminals.js';
import { deleteText, closedRecords, deletedRow, deleteNotices } from './wsdelete-model.js';
import { projectRootRemovalText } from './project-root-model.js';
import { shortcutOf } from './commands.js';
import { uiStatus, stateLabel, attention, asking, wakeupOf } from './agentstate.js';
import { riskyTip } from './effects-model.js';
import { agentRows, agentPreview, sidebarGroupItem, sidebarRowIndicator, agentBusy, agentWaiting, agentDisplayStatus, agentDisplayText, childRunLines, titleParts, matchesAgent, agentRowSig, heldOrder, rowTitle, agentNameTags, tagsByRun, taggedName, selectsOnPress, rowWord, rowAge, rowModel, topicParts, nextRowTick, enterTarget, justStarted, SIDEBAR_FILTERS, matchesStatusFilter, summarizeSidebarCounts, rowTrailingSignal } from './sidebar-model.js';
import { unseenIn, markSeen } from './seen-all.js';
import { projectSubagents, subagentAgeSig } from './sidebar-subagents-model.js';
import { leadBadge } from './lead-badge-model.js';
import { setRunTags } from './agent-name.js';
import { cacheSoonText } from './usage.js';
import { startClock } from './name-tags.js';
import { handedText } from './fork-model.js';
import { closePaneText } from './close-text.js';
import { idleAgents, retireConfirmed } from './retire-model.js';
import { interruptItem } from './interrupt.js';
import { restartItem } from './restart.js';
import { taskMenuItems, workspaceTaskItems, retireTasksDialog } from './tasks.js';
import { withNew } from './whats-new.js';
import { createImeGuard, bindImeGuard } from './ime.js';
import { setupMenuItems } from './worktreesetup.js';
import { withBackgroundAgents, backgroundControls, backgroundRow } from './background.js';
import { deferRender } from './press.js';
import { captureFocusTarget, findFocusTarget } from './focus.js';
import { count } from './perf.js';
import { errorLine } from './error-model.js';
import { endReason, earlyEnd } from './end-reason-model.js';
import { pendingText } from './restore-model.js';
import { HOOK_FAILURE_TEXT, RESTART_LABEL, hookFailureTitle, runningWorkflows, workflowLine } from './agent-insight-model.js';
import { unmanagedAgents } from './manual-agents.js';
import { acknowledgeWaiting } from './agentstate.js';
import { requirementLine } from './taskflow-model.js';
import { answerable, answerMenuItems } from './agent-answer.js';
import { initBgTasks, bgTasks, openBgTask } from './bgtasks.js';
import { sidebarTasks, VISIBLE_TASKS, rowDetail, rowState, rowTone } from './bgtasks-model.js';
import { agentNotifyItems, workspaceNotifyItems } from './agentnotify.js';
import { agentBudgetItems } from './agentbudget.js';
import { awayTip } from './away.js';
import { openSettings } from './settings.js';
import { openWorkspaceDetails } from './workspace-notes.js';
import { hasDetails, detailsText } from './workspace-notes-model.js';
import { workspaceStatusItems, workspaceStatusMark, setWorkspaceStatus } from './workspace-status.js';
import { workspaceStatusLabel, newWorkspaceStatusHint } from './workspace-status-model.js';
import { openInAppItems } from './open-in-app.js';
import { workspaceLineage, visibleLineage } from './workspace-lineage-model.js';
import { initWorkspaceLineage, workspaceLineageItems } from './workspace-lineage.js';
import { orderedProjects, pinnedItems } from './project-layout-model.js';
import { workspacePinItems, projectPinItems, toggleProjectPin } from './project-layout.js';
import { repoImportPanel } from './repo-import.js';

let el, treeEl, searchEl, hooks, filterLabel, extraFilters, filterButtons, seenBarEl, seenCountEl;
let loadError = null;
// Until the first Project/Workspace list answers, an empty list is not 「暂无项目」:
// a slow first read showed that empty state (and a 0 count) for a round trip.
let listsRead = false;
bus.on('workspace-lists', () => { listsRead = true; });
let q = '';
let statusFilter = 'all';
export function getStatusFilter() { return statusFilter; }
export function setStatusFilter(next) {
  const value = SIDEBAR_FILTERS.includes(next) ? next : 'all';
  if (statusFilter === value) return statusFilter;
  statusFilter = value;
  render();
  return statusFilter;
}
let markingSeen = false;
const agentsByWsFor = (hostID = activeHostID(), focused = hostFocused(hostID)) => (
  typeof app.agentsByWs?.bound === 'function' ? app.agentsByWs.bound(hostID) : (focused ? app.agentsByWs : null)
);
function sidebarHostLists(views = hostViews()) {
  const lists = views.map((view) => {
    const focused = view.id === activeHostID();
    const cat = focused ? { projects: app.projects, workspaces: app.workspaces, projectLayout: app.projectLayout } : catalogOf(view.id);
    const layout = focused ? app.projectLayout : (cat?.projectLayout || { groups: [], pinnedProjects: [], pinnedWorkspaces: [] });
    return { view, focused, cat, projects: cat?.projects || [], workspaces: cat?.workspaces || [], layout };
  });
  if (!lists.some((l) => l.view.id === activeHostID())) {
    lists.unshift({
      view: { id: activeHostID(), name: '本地', kind: 'local', state: 'online', online: true },
      focused: true, cat: null, projects: app.projects, workspaces: app.workspaces, layout: app.projectLayout,
    });
  }
  return lists;
}
// Persona sidebar treats finished-unseen managed Agents as `unread-done`
// indefinitely (without attention()'s 30-minute UNREAD_FOR expiry).
const isUnseenDoneCard = (a) => !!a && agentDisplayStatus(a) === 'done' && a.unread === true
  && !(a.backgroundCommands > 0) && !asking(a) && !wakeupOf(a);
function unseenFocusedCards(lists = sidebarHostLists()) {
  const candidates = [];
  for (const l of lists) {
    if (!l.focused && !l.view?.online) continue;
    const byWsMap = agentsByWsFor(l.view.id, l.focused);
    const hostTerms = l.focused ? agentTerminals() : (agentTerminalCache.bound(l.view.id).get('all') || []);
    const byWs = new Map();
    for (const t of hostTerms || []) {
      if (!t || !t.alive || !t.ws) continue;
      if (!t.agent?.run && !t.unmanaged?.engine) continue;
      let list = byWs.get(t.ws);
      if (!list) { list = []; byWs.set(t.ws, list); }
      list.push(t);
    }
    for (const ws of l.workspaces || []) {
      if (!ws?.id) continue;
      const managed = byWsMap?.get(ws.id) || [];
      const terms = byWs.get(ws.id) || [];
      if (!managed.length && !terms.length) continue;
      for (const r of agentRows(ws.id, managed, terms)) {
        if (r.managed && r.agent?.run && sidebarRowIndicator(r) === 'unread-done') candidates.push(r.agent);
      }
    }
  }
  if (typeof unseenIn === 'function') return unseenIn(candidates, { match: isUnseenDoneCard });
  return candidates;
}
function syncTriageBars(counts, pinnedCount, unseenCardCount) {
  if (filterButtons) {
    const pinned = statusFilter === 'pinned';
    const label = pinned ? '固定' : '项目';
    if (filterLabel.textContent !== label) filterLabel.textContent = label;
    const enabled = !!(pinned || pinnedCount || unseenCardCount);
    if (!enabled) extraFilters.open = false;
    extraFilters.hidden = !enabled;
    const spec = [
      ['all', null, true],
      ['unseen', counts.unseen, true],
      ['working', counts.working, true],
      ['attention', counts.attention, true],
      ['pinned', pinnedCount, pinnedCount > 0 || pinned],
    ];
    for (const [id, n, visible] of spec) {
      const item = filterButtons[id];
      if (!item) continue;
      if (item.btn.hidden !== !visible) item.btn.hidden = !visible;
      const pressed = String(statusFilter === id);
      if (item.btn.getAttribute('aria-pressed') !== pressed) item.btn.setAttribute('aria-pressed', pressed);
      if (item.countEl) {
        const txt = n > 0 ? String(n) : '';
        if (item.countEl.textContent !== txt) item.countEl.textContent = txt;
        if (item.countEl.hidden !== !(n > 0)) item.countEl.hidden = !(n > 0);
        const aria = n > 0 ? `筛选：${item.label}（${n}）` : `筛选：${item.label}`;
        if (item.btn.getAttribute('aria-label') !== aria) item.btn.setAttribute('aria-label', aria);
      }
    }
  }
  if (seenBarEl && seenCountEl) {
    const showSeen = unseenCardCount > 0;
    if (seenBarEl.hidden !== !showSeen) seenBarEl.hidden = !showSeen;
    const text = `${unseenCardCount} 个完成未看`;
    if (seenCountEl.textContent !== text) seenCountEl.textContent = text;
  }
}
let focusKey = null;
let tabStopRow = null;
let tabStopFocusKey = null;
let renaming = null;
let renameRenderPending = false;
let groups = new Map(); // project id -> {key, nodes}: last render's rows of that project (W8)
const groupSig = (v) => { try { return JSON.stringify(v); } catch { return null; } };
// The rows each cached group now has in the tree. Outside render() on
// purpose: a closure in render() over the placed nodes would put them in the
// scope every row handler of that render keeps, and a kept group's handlers
// then hold the previous render's rows, which hold theirs (soak-web: +4
// detached rows per workspace switch, int45).
function keptGroups(next, placed) {
  const kept = new Map();
  for (const [id, g] of next) kept.set(id, { key: g.key, nodes: placed.slice(g.start, g.end) });
  return kept;
}
let navSeq = 0;
// Every workspace's terminals, used only to render Agent rows. The active
// workspace's terminal lifecycle stays owned by terminals.js.
const agentTerminalCache = new HostScopedMap(); // 'all' -> every workspace's terminals, per host
let terminalMissed = false;
let terminalSeq = 0;
let terminalRead = null;
bus.on('terminal-will-focus', () => { navSeq++; });
bus.on('terminal-focus', () => { navSeq++; pickedAgent = null; });
bus.on('workspace', () => { pickedAgent = null; });
bus.on('host', () => { pickedAgent = null; });
let pickedAgent = null; // a sidebar selection independent from the visible terminal
// The Agent an Agent-row click is taking the view to: the tree shows it as
// the current row until the focus lands (any focus event ends it), so the
// row pressed (N7) does not hand the mark to its workspace for the switch.
let landing = null; // { hostID, ws, id, seq }
const landingOn = () => (landing && landing.seq === navSeq && landing.ws === app.wsId
  && (typeof sameHostID === 'function' ? sameHostID(landing.hostID || activeHostID(), activeHostID()) : (!landing.hostID || landing.hostID === activeHostID()))
  ? landing.id : null);
// N7: a left press on a Workspace or Agent row selects it in the press's own
// frame and an Agent row of the context on screen shows its pane
// (showOnPress); the click then runs the row's action, whose render takes
// over. Only attributes change: the tree is press-deferred (press.js) and its
// order held under the pointer (OR-006). A press that ends without that click
// (a drag, a release elsewhere, a cancel) puts the marks and the pane back.
let pressed = null; // { row, was: [[row, aria-selected]], undo, renderSeq }
let renderSeq = 0;
function invalidateRowCache(x) {
  delete x._sidebarKey;
  const card = x.closest('.ws-card');
  if (card) {
    delete card._sidebarKey;
    if (card._sidebarGroup) groups.delete(card._sidebarGroup);
  }
}
const rowFocusKey = (r) => (r?.dataset?.host && r.dataset.kind === 'agent' ? `${r.dataset.host}|${r.dataset.id}` : r?.dataset?.id || null);
function ownerAgentRow(target) {
  const sub = target?.closest?.('.subagent-row') ? target.closest('.agent-sublist') : null;
  if (!sub?.dataset?.sublistFor || !treeEl) return null;
  const scope = sub.closest?.('.ws-card') || treeEl;
  return scope.querySelector(`[data-id="${CSS.escape('agent:' + sub.dataset.sublistFor)}"]`);
}
function pressSelect(e) {
  const r = e.target.closest('.t-row') || ownerAgentRow(e.target);
  if (!r || !r.matches('.agent-row, .ws-row') || !selectsOnPress(e) || e.target.closest('.row-actions, button, input, a, .tw')) return;
  const sameHost = !r.dataset.host || r.dataset.host === activeHostID();
  if (r.classList.contains('ws-row') && sameHost && r.dataset.ws === app.wsId) return; // its click changes no current row
  unpress();
  const all = rows();
  const changed = [];
  for (const x of all) {
    const prev = x.getAttribute('aria-selected');
    const next = String(x === r);
    if (prev !== next) {
      changed.push([x, prev]);
      x.setAttribute('aria-selected', next);
    }
  }
  // Only invalidate cached keys on the actually mutated rows, their owning
  // workspace cards, and their owning project groups (instead of nuking all
  // sidebar render caches on every click).
  for (const [x] of changed) invalidateRowCache(x);
  if (!changed.length) delete r._sidebarKey;
  const was = changed;
  // B5: 点侧栏 Agent 行默认只选中、不跳转主视图（设置「侧栏点击跟随」默认关）；
  // 显式开启后才恢复自动跟随切换到该 Agent 终端。
  const undo = app.settings.sidebarFollowOnPress && r.dataset.kind === 'agent' && sameHost && r.dataset.ws === app.wsId ? showOnPress(r.dataset.id.slice('agent:'.length)) : null;
  pressed = { row: r, was, undo, renderSeq };
}
function unpress() {
  const p = pressed;
  pressed = null;
  if (!p) return;
  p.undo?.();
  let mutated = false;
  for (const [x, v] of p.was) {
    if (!x.isConnected) continue;
    if (x.getAttribute('aria-selected') !== v) {
      x.setAttribute('aria-selected', v);
      invalidateRowCache(x);
      mutated = true;
    }
  }
  if (mutated && p.renderSeq !== renderSeq) renderSoon();
}
// Collapsed project / workspace ids are the focused host's own: the same id on
// another host is another row. Each host's set is read from its storage key once.
const COLLAPSED_PROJECTS = 'loom.sidebar.projects.collapsed';
const COLLAPSED_WORKSPACES = 'loom.sidebar.workspaces.collapsed';
const sidebarSets = new Map(); // host-scoped storage key -> Set
function sidebarSet(base, hostID = activeHostID()) {
  const key = storageSlot(base, hostID);
  let set = sidebarSets.get(key);
  if (!set) { set = new Set(store.get(key, [])); sidebarSets.set(key, set); }
  return set;
}
const collapsedProjects = (hostID) => sidebarSet(COLLAPSED_PROJECTS, hostID);
const collapsedWorkspaces = (hostID) => sidebarSet(COLLAPSED_WORKSPACES, hostID);
const saveCollapsed = (hostID = activeHostID()) => store.set(storageSlot(COLLAPSED_PROJECTS, hostID), [...collapsedProjects(hostID)]);
const saveCollapsedWorkspaces = (hostID = activeHostID()) => store.set(storageSlot(COLLAPSED_WORKSPACES, hostID), [...collapsedWorkspaces(hostID)]);
const rows = () => $$('.t-row', treeEl);
// ST-02: while the pointer is over the sidebar, Agent rows keep the order
// they were drawn in (wsId -> row keys); `moved` says a newer order waits.
let hold = null;
const HOLD_IDLE = 1500; // a resting pointer is not aiming any more
let holdTimer = 0;
let holdAt = 0;
function bumpHold(create = true) {
  if (!hold) {
    if (!create) return;
    hold = startHold();
  }
  holdAt = Date.now();
  if (!holdTimer) holdTimer = setTimeout(onHoldTimer, HOLD_IDLE);
}
function onHoldTimer() {
  holdTimer = 0;
  if (!hold) return;
  const elapsed = Date.now() - holdAt;
  if (elapsed >= 0 && elapsed < HOLD_IDLE) {
    holdTimer = setTimeout(onHoldTimer, HOLD_IDLE - elapsed);
    return;
  }
  releaseHold();
}
function releaseHold() {
  if (holdTimer) { clearTimeout(holdTimer); holdTimer = 0; }
  holdAt = 0;
  const moved = hold?.moved;
  hold = null;
  if (moved) renderSoon();
}
const holdKeyOf = (hostID, wsId) => `${hostID || activeHostID()}|${wsId}`;
function holdRows(holdKey, items) {
  if (!hold) return items;
  const next = heldOrder(items, hold.order.get(holdKey));
  if (next.some((it, i) => it !== items[i])) hold.moved = true;
  hold.order.set(holdKey, next.map((it) => it.terminalId));
  return next;
}
// The order on screen when the pointer arrives is the one to keep, even if
// the next render is the first to see a new state.
function startHold() {
  const order = new Map();
  for (const r of treeEl.querySelectorAll('.agent-row[data-kind="agent"]')) {
    const host = r.dataset.host || r.closest?.('[data-ws-card-host]')?.dataset.wsCardHost || activeHostID();
    const key = holdKeyOf(host, r.dataset.ws);
    if (!order.has(key)) order.set(key, []);
    order.get(key).push(r.dataset.id.slice('agent:'.length));
  }
  return { order, moved: false };
}

export function initSidebar(node, hk) {
  el = node; hooks = hk;
  initWorkspaceLineage({ reveal: revealWorkspace, pick: (...args) => hooks.pick(...args) });
  // An explicit sidebar action cancels an unfinished composition before its
  // blur can save phonetic text. Keep the DOM until the click is delivered.
  el.addEventListener('pointerdown', (e) => {
    if (renaming?.composing && !e.target.closest('.ws-rename')) renaming.cancelOnBlur = true;
  }, true);
  el.addEventListener('pointermove', (e) => {
    if (e.pointerType === 'touch') return;
    bumpHold(true);
  });
  el.addEventListener('pointerleave', releaseHold);
  document.addEventListener('visibilitychange', () => {
    if (document.hidden) { clearTimeout(wordTimer); wordTimer = 0; return; }
    if (wordTimer === 0) render();
  });
  // Rows without a menu, the gaps between them and the header must not open
  // the WebView's own menu; text fields keep theirs (copy/paste).
  el.addEventListener('contextmenu', (e) => { if (!e.target.closest('input, textarea')) e.preventDefault(); });
  el.addEventListener('click', () => {
    const draft = renaming;
    if (draft?.cancelOnBlur) queueMicrotask(() => {
      if (renaming === draft) { renaming = null; render(); }
    });
  }, true); // row actions stop bubbling; repaint after their click is delivered
  const searchIme = typeof createImeGuard === 'function' ? createImeGuard() : null;
  searchEl = h('input', { type: 'search', placeholder: '搜索项目、会话或任务', 'aria-label': '筛选项目、工作区与 Agent', spellcheck: 'false',
    oninput: () => { q = searchEl.value.trim(); render(); },
    onkeydown: (e) => {
      if (searchIme?.ownsKeyDown(e)) { if (e.key === 'Escape') e.stopPropagation?.(); return; }
      if (e.key === 'Escape' && (searchEl.value || statusFilter !== 'all')) {
        e.preventDefault(); e.stopPropagation();
        if (searchEl.value) { searchEl.value = ''; q = ''; }
        else { statusFilter = 'all'; }
        render();
      }
      if (e.key === 'ArrowDown') { e.preventDefault(); rows()[0]?.focus(); }
      if (e.key === 'Enter') {
        e.preventDefault();
        // ST-10: the matching Agent, unless a workspace's own name matched.
        const rs = rows();
        rs[enterTarget(rs.map((r) => ({ kind: r.classList.contains('agent-row') ? 'agent' : r.classList.contains('ws-row') ? 'ws' : '', nameHit: r.classList.contains('name-hit') })))]?.click();
      }
    } });
  if (searchIme && typeof bindImeGuard === 'function') bindImeGuard(searchEl, searchIme);
  treeEl = h('div.sb-tree', { role: 'tree', 'aria-label': '项目、工作区与 Agent' });
  treeEl.addEventListener('keydown', onTreeKey);
  treeEl.addEventListener('wheel', () => {
    bumpHold(true);
  }, { passive: true });
  treeEl.addEventListener('scroll', () => {
    bumpHold(false);
  }, { passive: true });
  // FT31-03: an Agent row of this workspace and context drags its pane into
  // the layout; the click that follows the drag's release opens nothing.
  treeEl.addEventListener('pointerdown', (e) => {
    pressSelect(e);
    const r = e.target.closest('.agent-row[data-kind="agent"]');
    if (r && (!r.dataset.host || r.dataset.host === activeHostID())) startRowDrag(e, r, r.dataset.id.slice('agent:'.length), { onDrag: unpress });
  });
  treeEl.addEventListener('click', (e) => {
    // The pressed row's own click (or its nested subagent row) keeps what the press showed.
    if (pressed && (pressed.row.contains(e.target) || ownerAgentRow(e.target) === pressed.row)) pressed = null; else unpress();
    if (rowDragEnded()) { e.stopPropagation(); e.preventDefault(); }
  }, true);
  // A click follows its pointerup in the same task; still pressed after that
  // task, the press ended without one.
  document.addEventListener('pointerup', () => { const p = pressed; if (p) setTimeout(() => { if (pressed === p) unpress(); }); }, true);
  document.addEventListener('pointercancel', unpress, true);
  window.addEventListener('blur', unpress);
  // N5: a mouse resting on another workspace's row or Agent row prefetches it
  // (main.js). Moving between a row's own children is not leaving it.
  treeEl.addEventListener('pointerover', (e) => {
    if (e.pointerType === 'touch') return;
    const t = prefetchTarget(e.target.closest?.('.t-row') || ownerAgentRow(e.target));
    if (t) hooks.prefetch?.(t); else hooks.prefetchLeave?.();
  });
  treeEl.addEventListener('pointerout', (e) => {
    const to = e.relatedTarget?.closest?.('.t-row') || ownerAgentRow(e.relatedTarget);
    if (!to || !treeEl.contains(to)) hooks.prefetchLeave?.();
  });
  treeEl.addEventListener('focusin', (e) => {
    const r = e.target.closest('.t-row');
    if (r) {
      focusKey = rowFocusKey(r);
      tabStopRow = r;
      tabStopFocusKey = focusKey;
      for (const x of rows()) {
        const want = x === r ? 0 : -1;
        if (x.tabIndex !== want) x.tabIndex = want;
      }
    }
  });
  filterLabel = h('span.sb-filter-label', '项目');
  const makeFilterBtn = (id, label, short = label) => {
    const countEl = id === 'all' ? null : h('span.sb-agent-filter-count', { 'aria-hidden': 'true' });
    const btn = h('button.sb-agent-filter', {
      type: 'button',
      dataset: { filter: id },
      'aria-pressed': id === 'all' ? 'true' : 'false',
      'aria-label': `筛选：${label}`,
      title: id === 'all' ? '显示全部项目和会话' : id === 'attention' ? '等你回答、确认或处理错误的会话' : `只看${label}（Esc 恢复全部）`,
      onclick: () => {
        const direct = id !== 'pinned';
        if (extraFilters.open) {
          extraFilters.open = false;
          if (!direct) trigger.focus();
        }
        setStatusFilter(!direct && statusFilter === id ? 'all' : id);
      },
    }, h('span.sb-agent-filter-label', label),
      label !== short ? h('span.sb-filter-brief', { 'aria-hidden': 'true' }, short) : null, countEl);
    return { id, label, btn, countEl };
  };
  filterButtons = {
    all: makeFilterBtn('all', '全部'),
    working: makeFilterBtn('working', '运行中', '运行'),
    attention: makeFilterBtn('attention', '需要你', '等你'),
    unseen: makeFilterBtn('unseen', '完成未看', '未看'),
    pinned: makeFilterBtn('pinned', '已固定'),
  };
  // Keep the tree at a fixed height while statuses arrive under the pointer.
  const trigger = h('summary', { title: '其他筛选与已读操作' }, filterLabel, icon('chevron'));
  seenCountEl = h('span.sb-agent-seen-count.sr-only');
  seenBarEl = h('div.sb-agent-seen-bar', { hidden: true },
    h('button.sb-agent-seen-btn', {
      type: 'button',
      'aria-label': '全部标为已看',
      title: '将全部做完未看的 Agent 标为已看（等你回答和出错的不动）',
      onclick: async (e) => {
        if (markingSeen) return;
        const cards = unseenFocusedCards();
        if (!cards.length || typeof markSeen !== 'function') return;
        const btn = e?.currentTarget;
        markingSeen = true;
        if (btn) btn.disabled = true;
        try {
          await markSeen(cards, { match: isUnseenDoneCard });
          renderSoon();
        } finally {
          markingSeen = false;
          if (btn) btn.disabled = false;
        }
      },
    }, '全部已读'),
    seenCountEl);
  extraFilters = h('details.sb-filter-extra', {
    hidden: true,
    onfocusout: (e) => {
      if (e.relatedTarget && !extraFilters.contains(e.relatedTarget)) extraFilters.open = false;
    },
  }, trigger, h('div.sb-filter-menu', { role: 'group', 'aria-label': '其他筛选' },
    filterButtons.pinned.btn, seenBarEl));
  const filterBarEl = h('div.sb-agent-filters', {
    hidden: false,
    onkeydown: (e) => {
      if (e.key !== 'Escape' || !extraFilters.open && statusFilter === 'all') return;
      e.preventDefault(); e.stopPropagation();
      if (extraFilters.open) { extraFilters.open = false; trigger.focus(); }
      else setStatusFilter('all');
    },
  }, extraFilters, h('span.sb-title', '项目'),
  h('div.sb-scope', { role: 'group', 'aria-label': '会话筛选' }, filterButtons.all.btn, filterButtons.working.btn,
    filterButtons.attention.btn, filterButtons.unseen.btn));
  document.addEventListener('pointerdown', (e) => {
    if (extraFilters.open && !extraFilters.contains(e.target)) extraFilters.open = false;
  });
  const openMore = ({ currentTarget: anchor }) => {
    const rect = anchor.getBoundingClientRect();
    contextMenu(rect.right, rect.bottom + 4, [
      { label: '总览', onClick: () => bus.emit('run', 'overview') },
      { label: '活动时间线', onClick: () => bus.emit('run', 'activityTimeline') },
      { label: '技能中心', onClick: () => bus.emit('run', 'skillsCenter') },
      { label: '只读会诊', onClick: () => bus.emit('run', 'readonlyConsult') },
      { label: '自动化', onClick: () => openSettings('automation') },
      '-',
      { label: '新建工作区…', icon: 'plus', onClick: () => newWorkspace() },
      { label: '选择工作目录', icon: 'folderOpen', onClick: () => openDirectories(app.ws) },
    ], { label: '更多工具', anchor });
  };
  const modeButton = (key, label, title) => h('button.sb-mode', {
    type: 'button', title, dataset: { mode: key },
    onclick: () => { if (app.settings.workspaceMode !== key) bus.emit('run', 'toggleWorkspaceMode'); },
  }, label);
  const session = modeButton('session', '会话', '会话模式 · 交代任务、查看进展与结果');
  const terminal = modeButton('terminal', '终端', '终端模式 · 直接输入命令、查看实时输出');
  const syncMode = () => {
    const term = app.settings.workspaceMode !== 'session';
    terminal.setAttribute('aria-pressed', String(term));
    session.setAttribute('aria-pressed', String(!term));
    searchEl.placeholder = term ? '搜索项目、会话或任务' : '搜索项目、工作区或会话';
  };
  syncMode();
  bus.on('settings', syncMode);
  el.append(
    h('div.sb-mast',
      h('div.sb-brand', h('img', { src: asset('/favicon.svg'), alt: '', width: 19, height: 19 }), 'Argo'),
      h('div.sb-modes', { role: 'group', 'aria-label': '工作模式' }, session, terminal)),
    h('nav.sb-nav', { 'aria-label': '全局导航' },
      h('button.sb-nav-item', { type: 'button', title: '历史会话', onclick: () => bus.emit('run', 'sessionLibrary') }, '历史会话'),
      h('button.sb-nav-item', { type: 'button', title: '后台任务', onclick: () => bus.emit('run', 'taskHistory') }, '后台任务'),
      h('button.sb-nav-item.sb-more', { type: 'button', 'aria-haspopup': 'menu', 'aria-label': '更多工具', title: '更多工具', onclick: openMore }, icon('more'))),
    h('div.sb-search', icon('search'), searchEl),
    h('div.sb-head', filterBarEl,
      h('button.icon-btn', { type: 'button', title: '新建项目', 'aria-label': '新建项目', onclick: () => newProject() }, icon('folderPlus'))),
    awayTip(),
    treeEl,
    h('div.sb-foot',
      h('button.sb-nav-item', { type: 'button', title: `设置 (${shortcutOf('settingsPanel')})`, 'aria-label': '设置', onclick: () => bus.emit('run', 'settingsPanel') }, '设置'),
      h('span.fill'),
      h('button.sb-nav-item', { type: 'button', title: `切换上下文 (${shortcutOf('switchContext')})`, 'aria-label': '切换上下文', onclick: () => bus.emit('run', 'switchContext') }, '快速切换', h('kbd', shortcutOf('switchContext')))));
  // A hidden page reads nothing; the shared request entry checks visibility
  // for lifecycle events, direct calls and in-flight rereads alike.
  const refresh = debounce(() => refreshAgentTerminals(), 350);
  // W3: an Agent event no longer triggers a second full /api/terminals read.
  // The event's own /api/agents response already carries state/unread/attention
  // and is rendered in place; the terminal list only changes on the events
  // below (its own lifecycle) or the 20 s fallback.
  // Local file/browser panes change the layout without changing this server
  // list. Other listeners still receive their layout notification.
  bus.on('terminals-changed', (change) => { if (change?.terminalListChanged !== false) refresh(); });
  bus.on('workspace', refresh);
  // FT106-02: folder-only projects are offered the repositories inside them.
  const hints = debounce(() => refreshRepoHints(), 800);
  bus.on('workspace', hints);
  bus.on('workspace-updated', hints);
  bus.on('hosts-removed', ids => {
    for (const id of ids) {
      bgTerminalReads.delete(id);
      repoHints.bound(id).clear();
      agentTerminalCache.bound(id).clear();
      seenRows.bound(id).clear();
      for (const key of [COLLAPSED_PROJECTS, COLLAPSED_WORKSPACES, REPO_HINT_OFF]) sidebarSets.delete(storageSlot(key, id));
    }
  });
  bus.on('workspace-deleted', ({ hostID, wsID } = {}) => {
    if (wsID) seenRows.bound(hostID || activeHostID()).delete(wsID);
  });
  bus.on('choose-project-repos', (id) => { const p = app.projects.find((x) => x.id === id); if (p) chooseProjectRepos(p); });
  hints();

  bus.on('workspace-updated', refresh);
  // WN: a saved note/link updates this row's marker without a terminals read.
  bus.on('workspace-details', () => render());
  bus.on('workspace-layout', () => render());
  bus.on('agent-extras', renderSoon);
  // The visible terminal is the sidebar's one current row. Follow focus
  // changes (Agent click, tab switch, pane click) without waiting for the
  // next terminal-list refresh.
  bus.on('terminal-focus', () => renderSoon());
  // A rename of a hand-started CLI arrives on the existing Agent event push.
  // Apply it in place so the sidebar row changes at once, without a fetch and
  // without waiting for the 20 s fallback refresh.
  bus.on('terminal-title', ({ hostID, id, title, pinned }) => {
    const list = agentTerminalCache.bound(hostID || activeHostID()).get('all');
    const t = (list || []).find((x) => x.id === id);
    if (!t) return;
    t.title = title;
    if (typeof pinned === 'boolean') t.pinned = pinned;
    delete list._etag;
    delete list._json;
    renderSoon();
  });
  bus.on('terminal-seen', ({ hostID, id, waitingIDs, stateStartedAt = '' }) => {
    const list = agentTerminalCache.bound(hostID).get('all');
    const t = (list || []).find((x) => x.id === id);
    const u = t?.unmanaged;
    let mutated = false;
    if (u?.state === 'waiting') {
      acknowledgeWaiting(u, waitingIDs);
      delete list._etag;
      delete list._json;
      mutated = true;
    } else if (u && u.state !== 'working' && (u.stateAt || u.stateStartedAt || '') === stateStartedAt) {
      u.unread = false;
      delete list._etag;
      delete list._json;
      mutated = true;
    }
    if (mutated || hostFocused(hostID)) renderSoon();
  });
  bus.on('agent-seen', ({ hostID, run, waitingIDs, state, stateStartedAt, errorAt }) => {
    const list = agentTerminalCache.bound(hostID).get('all');
    let mutated = false;
    for (const t of list || []) {
      if (t.agent?.run !== run) continue;
      if (t.agent.state === 'waiting') {
        acknowledgeWaiting(t.agent, waitingIDs);
        mutated = true;
      } else if (t.agent.state === state && t.agent.stateStartedAt === stateStartedAt
        && (t.agent.state !== 'error' || t.agent.errorAt === errorAt)) {
        t.agent.unread = false;
        mutated = true;
      }
    }
    if (mutated && list) {
      delete list._etag;
      delete list._json;
    }
    if (mutated || hostFocused(hostID)) renderSoon();
  });
  bus.on('seen-marked', ({ items } = {}) => {
    if (!Array.isArray(items) || !items.length) return;
    let mutated = false;
    for (const { run, hostID, at } of items) {
      if (!run) continue;
      const list = agentTerminalCache.bound(hostID || activeHostID()).get('all');
      let listMutated = false;
      for (const t of list || []) {
        if (t.agent?.run === run && t.agent.state === 'done' && t.agent.stateStartedAt === at && t.agent.unread) {
          t.agent.unread = false;
          if (t.agent.attention === 2) t.agent.attention = 0;
          listMutated = true;
        }
      }
      if (listMutated && list) {
        delete list._etag;
        delete list._json;
        mutated = true;
      }
    }
    if (mutated) renderSoon();
  });
  bus.on('seen-undone', ({ hostIDs, items } = {}) => {
    let mutated = false;
    if (Array.isArray(items) && items.length) {
      for (const { run, hostID, at } of items) {
        if (!run) continue;
        const list = agentTerminalCache.bound(hostID || activeHostID()).get('all');
        let listMutated = false;
        for (const t of list || []) {
          if (t.agent?.run === run && t.agent.state === 'done' && t.agent.stateStartedAt === at && !t.agent.unread) {
            t.agent.unread = true;
            if (!t.agent.attention) t.agent.attention = 2;
            listMutated = true;
          }
        }
        if (listMutated && list) {
          delete list._etag;
          delete list._json;
          mutated = true;
        }
      }
    } else {
      for (const h of Array.isArray(hostIDs) && hostIDs.length ? hostIDs : [activeHostID()]) {
        const list = agentTerminalCache.bound(h || activeHostID()).get('all');
        if (list) {
          delete list._etag;
          delete list._json;
          mutated = true;
        }
      }
    }
    if (mutated) renderSoon();
  });
  setInterval(() => {
    if (document.hidden) return;
    refresh();
    for (const v of hostViews()) {
      if (v.online && v.id !== activeHostID()) {
        void refreshBackgroundHostTerminals(v.id);
        if (typeof syncBackgroundHostAgents === 'function') void syncBackgroundHostAgents(v.id);
      }
    }
  }, 20000);
  // Manual CLIs have no run events. One shared read keeps their headers,
  // tabs, sidebar and counts current, including input from another client.
  // Ordinary shells retain the slower lifecycle fallback above. Stop the
  // fast timer while hidden. Resume only a missed read or a recognised CLI;
  // an unchanged shell-only page has nothing to refresh on visibility alone.
  const refreshManual = () => {
    if (agentTerminals().some((t) => t.alive && !t.agent && t.unmanaged?.engine)) refresh();
  };
  let manualTimer = null;
  const observeVisibility = () => {
    if (manualTimer !== null) clearInterval(manualTimer);
    manualTimer = null;
    if (document.hidden) return;
    if (terminalMissed || agentTerminals().some((t) => t.alive && !t.agent && t.unmanaged?.engine)) refreshAgentTerminals();
    manualTimer = setInterval(refreshManual, 1000);
  };
  document.addEventListener('visibilitychange', observeVisibility);
  refreshAgentTerminals();
  observeVisibility();
  bus.on('ssh-drops', () => renderSoon());
  bus.on('restore-pending', () => renderSoon());
  bus.on('bgtasks', () => { if (app.settings.workspaceMode !== 'session') renderSoon(); });
  bus.on('agents-host', () => renderSoon());
  bus.on('hosts', () => hydrateBackgroundHosts());
  bus.on('host', () => hydrateBackgroundHosts());
  bus.on('hosts-catalog', (hostID) => hydrateBackgroundHosts(typeof hostID === 'string' ? hostID : null));
  bus.on('remote-terminal-closed', ({ hostID } = {}) => {
    if (hostID && !hostFocused(hostID)) void refreshBackgroundHostTerminals(hostID);
  });
  initBgTasks();
}
export const focusFilter = () => { searchEl?.focus(); searchEl?.select(); };
// Every workspace's terminals as last read (⌘K finds Agents and terminals in them).
export const agentTerminals = () => agentTerminalCache.get('all') || [];
// A-01: the keyboard onto the tree's current row (its roving tabindex=0), else the filter.
export function focusTree() {
  const r = rows().find((x) => x.tabIndex === 0) || rows()[0];
  const target = r || searchEl;
  if (!target || target.offsetParent === null) return false;
  target.focus();
  return true;
}
export function setLoadError(message, retry = null, { silent = false } = {}) { loadError = message ? { message, retry } : null; if (!silent) render(); }

const bgTerminalReads = new Map(); // hostID -> { pending, promise }
async function refreshBackgroundHostTerminals(hostID) {
  if (!hostID || hostFocused(hostID) || document.hidden) return;
  if (!hostViews().some((v) => v.id === hostID && v.online)) return;
  const existing = bgTerminalReads.get(hostID);
  if (existing) { existing.pending = true; return existing.promise; }
  const read = { pending: false };
  bgTerminalReads.set(hostID, read);
  read.promise = (async () => {
    do {
      read.pending = false;
      try {
        const cache = agentTerminalCache.bound(hostID);
        const prev = cache.get('all');
        const sentEtag = prev?._etag || '';
        const startedAt = Date.now();
        const res = await apiFor(hostID).allTerminals({ quiet: true, conditional: { etag: sentEtag } });
        if (bgTerminalReads.get(hostID) !== read) return;
        if (res?.notModified) {
          if (sentEtag && prev && prev._etag !== sentEtag) { read.pending = true; continue; }
          if (res.etag && prev && prev._etag !== res.etag) Object.defineProperty(prev, '_etag', { value: res.etag, configurable: true });
          continue;
        }
        const list = res && 'notModified' in res ? res.data : res;
        if (!Array.isArray(list)) return;
        const observed = stampHost(list, hostID);
        if (res?.etag) Object.defineProperty(observed, '_etag', { value: res.etag, configurable: true });
        const nextJson = JSON.stringify(observed);
        const prevJson = prev?._json ?? JSON.stringify(prev);
        if (prevJson === nextJson) {
          if (res?.etag && prev) Object.defineProperty(prev, '_etag', { value: res.etag, configurable: true });
          if (prev && !prev._json) Object.defineProperty(prev, '_json', { value: nextJson, configurable: true });
          continue;
        }
        Object.defineProperty(observed, '_json', { value: nextJson, configurable: true });
        Object.defineProperty(observed, '_startedAt', { value: startedAt, configurable: true });
        cache.set('all', observed);
        bus.emit('agent-terminals', observed, hostID);
        if (treeEl) renderSoon();
      } catch { /* retried on next catalog/periodic tick */ }
    } while (read.pending && bgTerminalReads.get(hostID) === read && !document.hidden && !hostFocused(hostID));
  })();
  try { await read.promise; } finally { if (bgTerminalReads.get(hostID) === read) bgTerminalReads.delete(hostID); }
}
function hydrateBackgroundHosts(targetHostID = null) {
  if (document.hidden) return;
  for (const v of hostViews()) {
    if (!v.online || v.id === activeHostID()) continue;
    if (targetHostID && v.id !== targetHostID) continue;
    if (!agentTerminalCache.bound(v.id).has('all')) void refreshBackgroundHostTerminals(v.id);
    if (typeof syncBackgroundHostAgents === 'function') void syncBackgroundHostAgents(v.id);
  }
}

// GET /api/terminals without ws returns every workspace's terminal, including
// managed agent metadata and recognised unmanaged CLIs. A failed read keeps
// the previous rows instead of inventing an empty workspace.
export async function refreshAgentTerminals() {
  if (document.hidden) { terminalMissed = true; return; }
  terminalMissed = false;
  const hostID = activeHostID();
  // An event arriving during a GET must cause one read after it finishes.
  // Otherwise HTTP in-flight dedupe gives the newest event an old snapshot.
  if (terminalRead?.hostID === hostID) { terminalRead.pending = true; return terminalRead.promise; }
  const my = ++terminalSeq, read = { hostID, pending: false };
  terminalRead = read;
  read.promise = (async () => {
    do {
      read.pending = false;
      try {
        const cache = agentTerminalCache.bound(hostID);
        const prev = cache.get('all');
        const sentEtag = prev?._etag || '';
        const startedAt = Date.now();
        const res = await apiFor(hostID).allTerminals({ quiet: true, conditional: { etag: sentEtag } });
        if (my !== terminalSeq) return;
        if (res?.notModified) {
          if (sentEtag && prev && prev._etag !== sentEtag) {
            read.pending = true;
            continue;
          }
          if (res.etag && prev && prev._etag !== res.etag) Object.defineProperty(prev, '_etag', { value: res.etag, configurable: true });
          continue;
        }
        const list = res && 'notModified' in res ? res.data : res;
        if (!Array.isArray(list)) return;
        const observed = stampHost(list, hostID);
        if (res?.etag) Object.defineProperty(observed, '_etag', { value: res.etag, configurable: true });
        const nextJson = JSON.stringify(observed);
        const prevJson = prev?._json ?? JSON.stringify(prev);
        if (prevJson === nextJson) {
          if (res?.etag && prev) Object.defineProperty(prev, '_etag', { value: res.etag, configurable: true });
          if (prev && !prev._json) Object.defineProperty(prev, '_json', { value: nextJson, configurable: true });
          continue;
        }
        Object.defineProperty(observed, '_json', { value: nextJson, configurable: true });
        Object.defineProperty(observed, '_startedAt', { value: startedAt, configurable: true });
        cache.set('all', observed);
        bus.emit('agent-terminals', observed, hostID);
        if (hostFocused(hostID) && treeEl) renderSoon();
      } catch { /* the next agents/terminals/bus tick retries */ }
    } while (read.pending && my === terminalSeq && !document.hidden);
    if (read.pending && my === terminalSeq && document.hidden) terminalMissed = true;
  })();
  try { await read.promise; } finally { if (terminalRead === read) terminalRead = null; }
}

export function currentTree(ws = app.ws, { query = '', includeRetired = false, focus = true } = {}) {
  const isCur = ws?.id === app.wsId;
  const paths = focus ? treeFocus(ws) : new Set((ws?.roots || []).map((r) => r.path));
  return buildTree(ws, {
    selected: new Set(isCur ? app.ui.selected : []), agents: isCur ? withBackgroundAgents(agentsByContext(), ws) : new Map(),
    busy: isCur ? contextsWithTerminals() : new Set(), git: isCur ? app.git : new Map(), q: query, includeRetired, focus: paths,
  });
}

// Feature extensions remain available in the on-demand directory menu.
const ext = { menu: [], badge: [], done: [], agentMenu: [] };
// done(ws, task) → true: the task's work is finished (FT39-03, MRs merged).
// agentMenu(ws, item, title) → items for a managed Agent row's menu.
export function extendSidebar({ menu, badge, done, agentMenu } = {}) { if (menu) ext.menu.push(menu); if (badge) ext.badge.push(badge); if (done) ext.done.push(done); if (agentMenu) ext.agentMenu.push(agentMenu); }
// Agent pane/delivery modules keep their existing extension contract. The
// navigation shows aggregate states; the full Agent list belongs to overview.
const agentExtras = [];
// `nav` extras also show on the navigation's own Agent rows: the short-lived
// 「正在用 Mac/手机」 badge (PM-03), which must be visible without opening a list.
const navExtras = [];
export const addAgentRowExtra = (fn, { nav = false } = {}) => { agentExtras.push(fn); if (nav) navExtras.push(fn); };
const navExtraArg = (it, wsId) => ({
  ...(it.agent || {}),
  run: it.run || '',
  terminal: it.terminalId || it.agent?.terminal || '',
  unmanaged: !it.managed,
  ws: it.agent?.ws || wsId,
  ...(!it.managed ? { state: it.status, ask: it.ask || null, title: it.titleSource || '' } : {}),
});
// What the nav extras show on these rows: an input of the W8 group key, so a
// badge that comes or goes rebuilds its project's rows.
const navExtraSig = (items, wsId = '') => navExtras.length ? items.map((it) => (it.run || it.terminalId) ? navExtras.map((fn) => fn(navExtraArg(it, wsId))?.label ?? null) : null) : null;
const navExtraItemSig = (it, wsId = '') => {
  if (!navExtras.length || !(it.run || it.terminalId)) return null;
  const arg = navExtraArg(it, wsId);
  return navExtras.map((fn) => fn(arg)?.label ?? null);
};
// A badge source changed without an Agent event (a Mac/phone operation began
// or ended): an open activity list repaints its rows.
export const refreshAgentExtras = () => bus.emit('agent-extras');

function activity(ws, terminals = agentTerminals(), hostID = ws.hostID || activeHostID(), focused = hostFocused(hostID)) {
  const managed = agentsByWsFor(hostID, focused)?.get(ws.id) || [];
  const extra = unmanagedAgents(terminals, managed, ws.id);
  const extraTerms = extra.length ? new Set(extra.map((a) => a.terminal)) : null;
  const list = [...(extraTerms ? managed.filter((a) => !extraTerms.has(a?.terminal)) : managed), ...extra];
  const waiting = list.filter(agentWaiting).length;
  const active = list.filter(agentBusy).length;
  const errors = list.filter((a) => agentDisplayStatus(a) === 'error').length;
  const queued = list.reduce((n, a) => n + (a.queued || 0), 0);
  const label = [waiting && `${waiting} 等你回答`, active && `${active} 运行中`, errors && `${errors} 出错`, queued && `${queued} 排队`].filter(Boolean).join('，');
  return { waiting, active, errors, queued, label };
}
// FT63-04: terminals a dead ptyd left in another workspace (restore.js reads
// them all); the current workspace has the restore bar instead.
const restoreWaiting = (ws, hostID = activeHostID(), focused = hostID === activeHostID()) => {
  if (focused && ws.id === app.wsId) return 0;
  const map = typeof app.restorePending?.bound === 'function'
    ? app.restorePending.bound(hostID)
    : (focused ? app.restorePending : null);
  return map?.get(ws.id)?.n || 0;
};
// Project rows only raise what needs the user; totals live on the workspace rows.
function projectBadge(a) {
  return a.waiting ? h('span.needs-you', String(a.waiting), h('span.ny-word', ' 等你回答')) : a.errors ? statusEl('error', { sm: true }) : null;
}
// UD-05: 「退役空闲超过 24 小时的 Agent」. The list comes first (every entry
// checked, the user can untick); only a confirmed entry that is still idle
// when the button is pressed is closed. Nothing retires on its own.
const liveCard = (run, byWs = app.agentsByWs) => { for (const list of byWs.values()) { const a = list.find((x) => x.run === run); if (a) return a; } return null; };
export async function retireIdleAgents() {
  const hostID = activeHostID();
  const hostApi = apiFor(hostID);
  const byWs = typeof app.agentsByWs.bound === 'function' ? app.agentsByWs.bound(hostID) : app.agentsByWs;
  const workspaces = [...app.workspaces];
  const wsName = (id) => workspaces.find((w) => w.id === id)?.name || '';
  const list = idleAgents(byWs, wsName);
  if (!list.length) { toast('没有空闲超过 24 小时的 Agent'); return false; }
  const boxes = list.map((it) => h('input', { type: 'checkbox', checked: true, 'aria-label': `${it.title}，${it.workspace}，空闲 ${it.days} 天` }));
  const body = h('div.retire-list',
    h('p', '关闭这些 Agent 的终端会结束它们的进程；对话保存在会话库，可随时续接。'),
    h('ul', { role: 'list' }, ...list.map((it, i) => h('li', h('label.check', boxes[i], h('span.nm', it.title), h('span.sub', `${it.workspace} · 空闲 ${it.days} 天`))))));
  const ok = await modal({ title: `退役 ${list.length} 个空闲 Agent？`, body,
    buttons: [{ label: '取消', value: false }, { label: '退役所选', value: true, danger: true }] });
  if (ok !== true) return false;
  const chosen = list.filter((_, i) => boxes[i].checked);
  if (!chosen.length) return false;
  const r = await retireConfirmed(chosen, { current: (run) => liveCard(run, byWs), close: (id) => hostApi.deleteTerminal(id) });
  if (hostFocused(hostID)) {
    refreshAgentTerminals();
    bus.emit('agents-changed');
  }
  const parts = [`已退役 ${r.closed.length} 个`, r.skipped.length && `${r.skipped.length} 个已不再空闲，未关闭`, r.failed.length && `${r.failed.length} 个关闭失败：${r.failed[0].error}`].filter(Boolean);
  toast(parts.join('；'), r.failed.length ? 'err' : r.skipped.length ? 'warn' : undefined);
  return true;
}
export function revealWorkspace(id, { preserveFilter = false } = {}) {
  const cancelled = !!(renaming?.composing || renaming?.cancelOnBlur);
  if (cancelled) renaming = null;
  // The filtered tree expands matches transiently. Selecting one must not
  // rewrite its parent collapse preferences or the user's active query.
  if (preserveFilter && (q || statusFilter !== 'all')) {
    if (cancelled) render();
    return;
  }
  const ws = app.workspaces.find((w) => w.id === id);
  const entry = ws && workspaceLineage(app.workspaces).find((e) => e.id === id);
  let changed = false;
  if (ws) {
    // A cross-project child is drawn under its root's Project, and every
    // collapsed ancestor must open for explicit navigation to reveal the row.
    for (const projectID of new Set([ws.projectId, entry?.rootProjectId].filter(Boolean))) {
      if (collapsedProjects().delete(projectID)) changed = true;
    }
    for (const workspaceID of new Set([id, ...(entry?.ancestorIds || [])])) {
      if (collapsedWorkspaces().delete(workspaceID)) changed = true;
    }
  }
  if (changed) { saveCollapsed(); saveCollapsedWorkspaces(); }
  // Explicit navigation (palette/overview/new workspace) must reveal its row.
  if (ws && (q || statusFilter !== 'all')) { q = ''; statusFilter = 'all'; if (searchEl) searchEl.value = ''; changed = true; }
  if (changed || cancelled) render();
}
function toggleProject(id, hostID = activeHostID()) {
  if (renaming?.composing || renaming?.cancelOnBlur) renaming = null;
  const set = collapsedProjects(hostID);
  if (set.has(id)) set.delete(id); else set.add(id);
  saveCollapsed(hostID); render();
}
// EX1-01: row text changes by time alone (the time column 「5m」, 「疑似卡住」).
// One timeout for the next such moment of the drawn rows; none while the page
// is hidden (it redraws when it is shown again).
let wordTimer = 0;
// ST-20: the Agent rows each workspace had last render (terminal ids).
const seenRows = new HostScopedMap();
function scheduleWordTick(items) {
  clearTimeout(wordTimer);
  wordTimer = 0;
  if (typeof document !== 'undefined' && document.hidden) return;
  const t = nextRowTick(items);
  if (t !== null) wordTimer = setTimeout(render, Math.max(1000, t - Date.now() + 50));
}
let lineageCache = new Map();
function cachedWorkspaceLineage(workspaces, slot = 'default', nextCache = null) {
  if (!Array.isArray(workspaces)) return workspaceLineage(workspaces);
  const prev = lineageCache.get(slot);
  if (prev && prev.input.length === workspaces.length) {
    let same = true;
    for (let i = 0; i < workspaces.length; i++) {
      const w = workspaces[i], p = prev.input[i];
      if (w !== p.ws || w?.id !== p.id || (w?.parentId || '') !== p.parentId || (w?.projectId || '') !== p.projectId) {
        same = false;
        break;
      }
    }
    if (same) {
      if (nextCache) nextCache.set(slot, prev);
      return prev.value;
    }
  }
  const value = workspaceLineage(workspaces);
  const entry = {
    input: workspaces.map((w) => ({ ws: w, id: w?.id, parentId: w?.parentId || '', projectId: w?.projectId || '' })),
    value,
  };
  if (nextCache) nextCache.set(slot, entry);
  else lineageCache.set(slot, entry);
  return value;
}

// Preserve sidebar scroll position across background re-renders:
// 1) WebKit has no CSS overflow-anchor;
// 2) inner ws-card patching mutates height before treeEl is patched, which can
//    clamp scrollTop upward when the user is scrolled to the bottom.
function captureTreeScroll(scroller) {
  if (!scroller || !(scroller.scrollTop > 0)) return null;
  const scrollTop = scroller.scrollTop;
  const scrollHeight = scroller.scrollHeight || 0;
  const clientHeight = scroller.clientHeight || 0;
  const maxScroll = Math.max(0, scrollHeight - clientHeight);
  const atBottom = clientHeight > 0 && maxScroll > 0 && (maxScroll - scrollTop <= 4);
  if (typeof scroller.getBoundingClientRect !== 'function') {
    return { scroller, scrollTop, atBottom, anchorId: null, anchorCard: null, top: 0 };
  }
  const box = scroller.getBoundingClientRect();
  if (!box || !(box.height > 0)) {
    return { scroller, scrollTop, atBottom, anchorId: null, anchorCard: null, top: 0 };
  }
  for (const child of scroller.children || []) {
    if (typeof child.getBoundingClientRect !== 'function') continue;
    const cr = child.getBoundingClientRect();
    if (cr.bottom <= box.top || cr.top >= box.bottom) continue;
    if (child.dataset?.wsCard) {
      for (const inner of child.children || []) {
        if (typeof inner.getBoundingClientRect !== 'function') continue;
        const ir = inner.getBoundingClientRect();
        if (ir.bottom > box.top && ir.top < box.bottom && inner.dataset?.id) {
          return { scroller, scrollTop, atBottom, anchorId: inner.dataset.id, anchorHost: inner.dataset.host || child.dataset.wsCardHost || null, anchorCard: null, top: ir.top };
        }
      }
      return { scroller, scrollTop, atBottom, anchorId: null, anchorHost: null, anchorCard: `${child.dataset.wsCardHost || ''}|${child.dataset.wsCard}`, top: cr.top };
    }
    if (child.dataset?.id) {
      return { scroller, scrollTop, atBottom, anchorId: child.dataset.id, anchorHost: child.dataset.host || null, anchorCard: null, top: cr.top };
    }
  }
  return { scroller, scrollTop, atBottom, anchorId: null, anchorHost: null, anchorCard: null, top: 0 };
}

function restoreTreeScroll(saved) {
  if (!saved) return;
  const { scroller, scrollTop, atBottom, anchorId, anchorHost, anchorCard, top } = saved;
  const clientHeight = scroller.clientHeight || 0;
  const maxScroll = Math.max(0, (scroller.scrollHeight || 0) - clientHeight);
  if (atBottom && clientHeight > 0) {
    if (scroller.scrollTop !== maxScroll) scroller.scrollTop = maxScroll;
    return;
  }
  let node = null;
  if (anchorId) {
    node = anchorHost
      ? (scroller.querySelector(`[data-host="${CSS.escape(anchorHost)}"][data-id="${CSS.escape(anchorId)}"]`)
        || scroller.querySelector(`[data-ws-card-host="${CSS.escape(anchorHost)}"] [data-id="${CSS.escape(anchorId)}"]`)
        || scroller.querySelector(`[data-id="${CSS.escape(anchorId)}"]`))
      : scroller.querySelector(`[data-id="${CSS.escape(anchorId)}"]`);
  } else if (anchorCard) {
    const sep = anchorCard.indexOf('|');
    const host = anchorCard.slice(0, sep), ws = anchorCard.slice(sep + 1);
    for (const child of scroller.children || []) {
      if (child.dataset?.wsCard === ws && (child.dataset?.wsCardHost || '') === host) { node = child; break; }
    }
  }
  if (node && typeof node.getBoundingClientRect === 'function') {
    const moved = node.getBoundingClientRect().top - top;
    if (moved) scroller.scrollTop += moved;
    return;
  }
  if (clientHeight > 0 && scroller.scrollTop < scrollTop) {
    scroller.scrollTop = Math.min(scrollTop, maxScroll);
  }
}

// patchChildren may keep an existing row element instead of the freshly built
// one; keep the card's terminal → row map pointing at the mounted element.
function updateAgentRows(card, placed) {
  const rows = card?._agentRows;
  if (!rows) return;
  for (const r of placed) {
    const id = r?.dataset?.id;
    if (typeof id === 'string' && id.startsWith('agent:')) rows.set(id.slice('agent:'.length), r);
  }
}

export function render() {
  if (!treeEl) return;
  // Never replace the row under a pressed pointer: the browser would then
  // dispatch no click. Re-run after the click has been delivered.
  if (deferRender(render)) return;
  count('render.sidebar');
  if (renaming?.composing || renaming?.cancelOnBlur) { renameRenderPending = true; return; }
  renameRenderPending = false;
  renderSeq++;
  const active = document.activeElement;
  const renameFocus = active?.matches('.ws-rename') ? { id: active.dataset.renameWs, start: active.selectionStart, end: active.selectionEnd } : null;
  const hadFocus = treeEl.contains(document.activeElement);
  // Keep the row *and* the action inside it: closing a menu/dialog restores
  // focus to the row's button, and the refresh render that follows must put it
  // back on that button, not move it up to the row.
  const innerFocus = hadFocus && !renameFocus ? captureFocusTarget(active) : null;
  // Replacing a focused input fires blur in Chromium. As with terminal tab
  // rename, a render is not a user request to save the draft.
  if (renaming) renaming.rendering = true;
  // The rows are built aside and patched into the tree below, so a row that
  // looks the same keeps its element (hover, focus, animation).
  const out = [];
  if (loadError) out.push(h('div.sb-empty', loadError.message,
    loadError.retry ? h('div', h('button.btn.sm', { type: 'button', onclick: () => loadError.retry() }, icon('refresh'), '重试')) : null));
  const needle = q.toLocaleLowerCase();
  const activeFilter = statusFilter;
  const filtering = !!needle || activeFilter !== 'all';
  // Group projects in host order. Offline and empty hosts have their own row.
  const views = hostViews();
  const multi = views.length > 1;
  if (el) {
    const mh = String(multi);
    if (el.dataset.multiHost !== mh) el.dataset.multiHost = mh;
  }
  const lists = sidebarHostLists(views);
  const counts = { unseen: 0, working: 0, attention: 0 };
  let pinnedCount = 0;
  for (const l of lists) {
    const hostTerms = l.focused ? agentTerminals() : (agentTerminalCache.bound(l.view.id).get('all') || []);
    const byWs = agentsByWsFor(l.view.id, l.focused);
    const c = summarizeSidebarCounts(l.workspaces, byWs || new Map(), hostTerms);
    counts.unseen += c.unseen;
    counts.working += c.working;
    counts.attention += c.attention;
    const liveProjects = new Set(l.projects.map((p) => p.id));
    const liveWorkspaces = new Set(l.workspaces.map((w) => w.id));
    pinnedCount += new Set((l.layout?.pinnedProjects || []).filter((id) => liveProjects.has(id))).size
      + new Set((l.layout?.pinnedWorkspaces || []).filter((id) => liveWorkspaces.has(id))).size;
  }
  syncTriageBars(counts, pinnedCount, counts.unseen > 0 ? unseenFocusedCards(lists).length : 0);
  // Exactly one sidebar row is current: the Agent being viewed, or its
  // Workspace when the view shows no Agent. Identity comes from the visible
  // terminal, so an Agent event or a repaint recomputes the same answer.
  const currentAgent = pickedAgent ? (sameHostID(pickedAgent.host, activeHostID()) ? pickedAgent.id : null) : app.wsId ? landingOn() || currentTerminalId() : null;
  const cards = new Map(), headings = new Map();
  for (const node of treeEl.children) {
    if (node.dataset.wsCard) cards.set(`${node.dataset.wsCardHost}|${node.dataset.wsCard}`, node);
    else if (node.dataset.hostHeading) headings.set(node.dataset.hostHeading, node);
  }
  const nextGroups = new Map();
  const nextLineage = new Map();
  const drawnItems = [];
  const previewSyncs = [];
  let hostRows = 0;
  for (const list of lists) {
    const start = out.length;
    if (multi) {
      const { id, name } = list.view;
      const prev = headings.get(id);
      out.push(prev?.title === name ? prev : stamp(h('div.host-heading', {
        title: name, dataset: { hostHeading: id }, 'aria-hidden': 'true',
      }, h('span', name))));
    }
    const row = multi ? hostStatusRow(list) : null;
    if (row) { out.push(row); hostRows++; }
    renderProjects(list, { multi, needle, activeFilter, out, currentAgent, nextGroups, nextLineage, drawnItems, cards, previewSyncs });
    if (multi && out.length === start + 1) out.pop();
  }
  lineageCache = nextLineage;
  if (!lists.some((l) => l.projects.length) && !loadError && !hostRows) out.push(h('div.sb-empty', '新建的项目会列在这里；在主区新建即可。'));
  let hasRow = false;
  for (let i = 0; i < out.length; i++) {
    const n = out[i];
    if (n.classList?.contains('t-row') || n.dataset?.wsCard) { hasRow = true; break; }
  }
  if (filtering && !hasRow) {
    out.push(activeFilter !== 'all'
      ? h('div.sb-empty', (!q && {
          working: '没有运行中的会话', attention: '暂时没有需要你处理的会话', unseen: '已完成的会话都看过了',
        }[activeFilter]) || '没有符合筛选条件的项目、工作区或会话',
        h('div', h('button.btn.sm', { type: 'button', onclick: () => { statusFilter = 'all'; if (q) { q = ''; if (searchEl) searchEl.value = ''; } render(); } }, '查看全部')))
      : h('div.sb-empty', '没有匹配的项目、工作区或 Agent'));
  }
  // Skip captureTreeScroll / restoreTreeScroll layout reads and roving-tabIndex
  // scans when every top-level node is already in place with no pending updates.
  const treeUnchanged = out.length === treeEl.childNodes.length && out.every((node, i) => {
    if (node._sidebarChildren) return false;
    const card = node.dataset?.wsCard && cards.get(`${node.dataset.wsCardHost}|${node.dataset.wsCard}`);
    if (card && card !== node) return false;
    return (card || node) === treeEl.childNodes[i];
  });
  let keep = null;
  if (treeUnchanged && tabStopFocusKey === focusKey && tabStopRow?.isConnected && treeEl.contains(tabStopRow) && tabStopRow.tabIndex === 0) {
    keep = tabStopRow;
  } else {
    const rs = [];
    for (let i = 0; i < out.length; i++) {
      const n = out[i];
      if (n.classList?.contains('t-row')) { rs.push(n); continue; }
      const kids = n._sidebarChildren || (n.dataset?.wsCard ? n.children : null);
      if (!kids) continue;
      for (let j = 0; j < kids.length; j++) {
        const c = kids[j];
        if (c.classList?.contains('t-row')) rs.push(c);
      }
    }
    keep = rs.find((r) => rowFocusKey(r) === focusKey) || rs.find((r) => r.getAttribute('aria-selected') === 'true') || rs[0] || null;
    for (const r of rs) {
      const want = r === keep ? 0 : -1;
      if (r.tabIndex !== want) r.tabIndex = want;
    }
    tabStopRow = keep;
    tabStopFocusKey = focusKey;
  }
  const savedScroll = treeUnchanged ? null : captureTreeScroll(treeEl);
  if (treeUnchanged) {
    groups = keptGroups(nextGroups, out);
  } else {
    // Cache the nodes that are in the tree now: a row equal to the one shown
    // keeps the shown element, not the one just built.
    const stable = out.map((node) => {
      const children = node._sidebarChildren;
      delete node._sidebarChildren;
      const card = node.dataset.wsCard && cards.get(`${node.dataset.wsCardHost}|${node.dataset.wsCard}`);
      if (!card || card === node) {
        if (children) {
          const placed = patchChildren(node, children);
          for (let i = 0; i < placed.length; i++) if (children[i] === keep) keep = tabStopRow = placed[i];
          updateAgentRows(node, placed);
        }
        return node;
      }
      // The kept card takes the fresh card's own attributes (active, lineage
      // depth and parent, its indent style), writing only those that changed.
      for (const { name, value } of node.attributes) if (card.getAttribute(name) !== value) card.setAttribute(name, value);
      for (const { name } of [...card.attributes]) if (!node.hasAttribute(name)) card.removeAttribute(name);
      card._sig = node._sig;
      card._sidebarKey = node._sidebarKey;
      card._sidebarGroup = node._sidebarGroup;
      // Assign the roving tab stop above before comparing fresh/current rows.
      // Changing a summary must not discard unchanged Agent descendants.
      const next = children || [...node.childNodes];
      const placed = patchChildren(card, next);
      for (let i = 0; i < placed.length; i++) {
        placed[i]._sidebarKey = next[i]._sidebarKey;
        if (next[i] === keep) keep = tabStopRow = placed[i];
      }
      updateAgentRows(card, placed);
      return card;
    });
    const placedTop = patchChildren(treeEl, stable);
    for (let i = 0; i < placedTop.length; i++) if (stable[i] === keep) keep = tabStopRow = placedTop[i];
    groups = keptGroups(nextGroups, placedTop);
  }
  for (const s of previewSyncs) {
    const rowNode = s.card?._agentRows?.get(s.item.terminalId);
    if (rowNode?._previewSync) rowNode._previewSync(s.pv);
  }
  scheduleWordTick(drawnItems);
  if (renameFocus) {
    const input = treeEl.querySelector(`.ws-rename[data-rename-ws="${CSS.escape(renameFocus.id)}"]`);
    if (input && !input.disabled) { input.focus({ preventScroll: true }); input.setSelectionRange(renameFocus.start, renameFocus.end); }
  } else if (hadFocus && !treeEl.contains(document.activeElement) && !terminalFocusPending()) {
    // A terminal focus is on its way (the user just clicked an Agent row): it
    // runs only if nobody else took focus since the request, and a freshly
    // focused new row would count as someone else. Leave focus loose instead.
    // Passive focus restoration on re-render must NEVER yank treeEl's scrollTop
    // back to an off-screen focused row when the user has scrolled elsewhere.
    (findFocusTarget(innerFocus, treeEl) || keep)?.focus({ preventScroll: true });
  }
  if (!treeUnchanged) restoreTreeScroll(savedScroll);
  if (renaming) renaming.rendering = false;
}
// A remote host that is not up, whose projects could not be read, or that has
// none yet says so in one row above its projects: its state, how old the
// cached projects shown below it are, and the one action that helps.
function hostStatusRow({ view, cat, focused, projects }) {
  if (view.kind !== 'remote') return null;
  const issue = catalogIssue(view.id);
  const denied = authFailed(view.id);
  const loaded = !!cat;
  let state, action = null;
  if (!view.online) {
    state = stateText(view);
    const at = catalogOf(view.id)?.fetchedAt; // the focused host's lists are app's own, their age is the saved catalog's
    if (at && projects.length) {
      const cached = `项目缓存 · ${ageText(at)}`;
      // The active machine's connection and attempt count live in the status bar.
      state = focused && view.state === 'offline' && view.attempt > 0 ? cached : `${state} · ${cached}`;
    }
    if (view.action) action = { label: view.action.label, run: () => hostAction(view.action.op, view.id) };
  } else if (denied) {
    // The dev machine refused the shell's credential. The page's token dialog
    // would be the wrong next step; pairing that machine again is right (M1).
    state = '这台远程拒绝了 Argo 的凭据，请重新配对';
    action = { label: '重新配对', run: () => hostAction('pair', view.id) };
  } else if (issue) {
    state = issue.exhausted ? `${issue.message}（自动重试已停止 ${issue.failures}/${issue.max}）` : `${issue.message}，稍后自动重试`;
    action = { label: '重试', run: () => retryCatalog(view.id) };
  } else if (!loaded && !focused) {
    state = '正在读取项目…';
  } else if (!projects.length) {
    state = '已连接 · 还没有项目';
    action = { label: '新建项目', run: () => newProject({ hostID: view.id }) };
  } else return null;
  return stamp(h('div.host-row' + (view.online && !issue && !denied ? '' : '.down'), {
    role: 'group', 'aria-label': `${view.name}：${state}`, dataset: { host: view.id, hostRow: '1', id: `host:${view.id}` }, title: view.message || undefined,
  }, h('span.host-state', { title: state }, state),
  action ? h('button.btn.sm.host-action', { type: 'button', 'aria-label': `${view.name}：${action.label}`, onclick: action.run }, action.label) : null),
  view.id, action ? action.label : null, view.action?.op ?? null, denied ? 'denied' : null);
}

// Pinned is a compact jump list, not a second copy of each Workspace's Agents
// or counts. Its rows have distinct DOM ids; selection stays on the original row.
// Only pinned records enter this forest, so an unpinned parent/child never adds
// an extra row here. Pinned descendants still indent and collapse by lineage.
function renderPinned({ view, focused, workspaces, layout }, { projectMap, multi, needle, out, activityOf, wsSigOf, liveWs, nextLineage }) {
  const projectOf = (id) => projectMap.get(id);
  const items = pinnedItems(workspaces, layout?.pinnedWorkspaces || []).filter((ws) => !needle || ws.name.toLocaleLowerCase().includes(needle) || (projectOf(ws.projectId)?.name || '').toLocaleLowerCase().includes(needle));
  if (!items.length) return;
  const shown = visibleLineage(cachedWorkspaceLineage(items, `pinned:${view.id}`, nextLineage), collapsedWorkspaces(view.id), !!needle);
  out.push(stamp(h('div.pinned-head', { 'aria-hidden': 'true' }, icon('pin'), h('span', '已固定')), view.name));
  for (const entry of shown) {
    const ws = entry.ws, project = projectOf(ws.projectId), a = activityOf(ws);
    const status = a.waiting ? 'waiting' : a.errors ? 'error' : a.active ? 'working' : a.queued ? 'queued' : null;
    const open = !collapsedWorkspaces(view.id).has(ws.id) || !!needle;
    const pinnedRow = row({
      sig: ['pinned', view.id, focused, wsSigOf(ws), project?.name || '', entry.depth, entry.childIds, open],
      id: multi ? `pinned-ws:${view.id}:${ws.id}` : `pinned-ws:${ws.id}`, host: multi ? view.id : null, ws: ws.id, lvl: 1 + entry.depth, cls: 'ws-row pinned-ws-row' + (entry.hasChildren ? ' has-children' : ''), expanded: entry.hasChildren ? open : undefined,
      label: [ws.name, multi && view.name, ws.status && `人工状态 ${workspaceStatusLabel(ws.status)}`, '已固定', entry.hasChildren && `${entry.childIds.length} 个直接子工作区`, project?.name].filter(Boolean).join('，'),
      title: `${ws.name}${multi ? `\n${view.name}` : ''}\n已固定到顶部${project ? `\n${project.name}` : ''}`,
      kids: [statusEl(status || 'idle'), icon('pin', 'ic'), h('div.ws-identity', workspaceName(ws, view.id)), workspaceStatusMark(ws), project ? h('span.br', project.name) : null],
      onClick: (e) => { hooks.pick(ws.id, null, view.id, { focus: !!e?.detail }); },
      onToggle: entry.hasChildren ? () => toggleWorkspace(ws.id, view.id) : null,
      menu: focused ? (x, y) => wsMenu(x, y, liveWs(ws)) : null,
    });
    pinnedRow.dataset.lineageDepth = String(entry.depth);
    out.push(pinnedRow);
  }
}

// The projects of one host with their workspaces. Every host keeps its own
// expanded projects, workspaces, pinned items and session rows across host
// switches; opening one on another host moves the page to that host first.
function renderProjects({ view, focused, projects, workspaces, layout }, { multi, needle, activeFilter, out, currentAgent, nextGroups, nextLineage, drawnItems, cards, previewSyncs }) {
  const hostID = view.id;
  const now = Date.now();
  const hostLayout = layout || (focused ? app.projectLayout : null) || { groups: [], pinnedProjects: [], pinnedWorkspaces: [] };
  const pickedOnHost = !!(pickedAgent && sameHostID(pickedAgent.host, hostID));
  const hostCurrentAgent = pickedAgent ? (pickedOnHost ? pickedAgent.id : null) : (focused ? currentAgent : null);
  const sessionMode = app.settings?.workspaceMode === 'session';
  const showDelegates = !sessionMode;
  const filtering = !!needle || activeFilter !== 'all';
  const statusFiltering = activeFilter !== 'all' && activeFilter !== 'pinned';
  const projectMap = new Map(projects.map((p) => [p.id, p]));
  const showHost = multi || view.kind === 'remote';
  const rid = (kind, id) => (multi ? `${kind}:${hostID}:${id}` : `${kind}:${id}`);
  const terminalsByWs = new Map();
  const orphanUnmanaged = [];
  const hostTerminals = focused ? agentTerminals() : (agentTerminalCache.bound(hostID).get('all') || []);
  for (const t of hostTerminals) {
    if (!t || !t.alive) continue;
    if (t.ws) {
      let bucket = terminalsByWs.get(t.ws);
      if (!bucket) { bucket = []; terminalsByWs.set(t.ws, bucket); }
      bucket.push(t);
    } else if (!t.agent && t.unmanaged?.engine) {
      orphanUnmanaged.push(t);
    }
  }
  const activityCache = new Map();
  const activityOf = (ws) => {
    let a = activityCache.get(ws.id);
    if (!a) {
      const wsTerms = terminalsByWs.get(ws.id);
      const actTerms = orphanUnmanaged.length
        ? (wsTerms ? [...wsTerms, ...orphanUnmanaged] : orphanUnmanaged)
        : (wsTerms || []);
      a = activity(ws, actTerms, hostID, focused);
      activityCache.set(ws.id, a);
    }
    return a;
  };
  const wsSigCache = new Map();
  const wsSigOf = (ws) => {
    let sig = wsSigCache.get(ws.id);
    if (!sig) {
      const focus = focusPaths(ws);
      sig = [
        ws.id, ws.hostID || '', ws.projectId || '', ws.parentId || '',
        ws.name || '', ws.path || '', ws.status || '',
        hasDetails(ws.details) ? detailsText(ws.details) : '',
        focus.length,
        (ws.roots || []).filter((r) => !r.linked && !r.external).map((r) => r.path),
      ];
      wsSigCache.set(ws.id, sig);
    }
    return sig;
  };
  const pinnedProjects = new Set(hostLayout.pinnedProjects || []);
  const projectSigOf = (project) => [
    project.id, project.name || '', project.path || '',
    pinnedProjects.has(project.id),
    focused && repoHints.get(project.id)?.repos.length ? repoHintFolders(project).length : 0,
  ];
  const liveWs = (ws) => app.workspaces.find((w) => w.id === ws.id) || ws;
  const liveProject = (project) => app.projects.find((p) => p.id === project.id) || project;
  if (activeFilter === 'all') {
    renderPinned({ view, focused, workspaces, layout: hostLayout }, { projectMap, multi, needle, out, activityOf, wsSigOf, liveWs, nextLineage });
  }
  const pinned = new Set(hostLayout.pinnedWorkspaces || []);
  const lineage = cachedWorkspaceLineage(workspaces, `projects:${hostID}`, nextLineage);
  const ownByProject = new Map(), lineageByProject = new Map();
  for (const ws of workspaces) {
    const list = ownByProject.get(ws.projectId);
    if (list) list.push(ws); else ownByProject.set(ws.projectId, [ws]);
  }
  for (const entry of lineage) {
    const list = lineageByProject.get(entry.rootProjectId);
    if (list) list.push(entry); else lineageByProject.set(entry.rootProjectId, [entry]);
  }
  // Keep pinned projects first, then saved display order while removing the old group layer entirely.
  for (const project of orderedProjects(projects, hostLayout.groups || [], hostLayout.pinnedProjects || [])) {
    const ownMembers = ownByProject.get(project.id) || [];
    const members = lineageByProject.get(project.id) || [];
    const isProjectPinned = pinnedProjects.has(project.id);
    if (activeFilter === 'pinned' && !isProjectPinned && !members.some((e) => pinned.has(e.ws.id))) continue;
    const open = !collapsedProjects(hostID).has(project.id) || filtering;
    const hostSig = [multi, view.kind, view.name];
    const renderProjectRow = (containsActive, summary) => row({
      sig: [hostID, focused, projectSigOf(project)],
      id: rid('project', project.id), host: multi ? hostID : null, lvl: 0, cls: 'project-row' + (containsActive ? ' contains-active' : '') + (isProjectPinned ? ' is-pinned' : ''), expanded: open,
      label: [project.name, showHost && view.name, isProjectPinned && '已置顶', `${ownMembers.length} 个工作区`, containsActive && '包含当前工作区', summary.waiting && `${summary.waiting} 等你回答`, summary.active && `${summary.active} 运行中`, summary.errors && `${summary.errors} 出错`, summary.queued && `${summary.queued} 排队`].filter(Boolean).join('，'),
      title: `${project.name}${showHost ? `\n${view.name}` : ''}${isProjectPinned ? '\n已置顶项目' : ''}\n${project.path}`, onClick: () => toggleProject(project.id, hostID), onToggle: () => toggleProject(project.id, hostID),
      kids: [h('span.nm', project.name),
        isProjectPinned ? h('span.project-pin', { title: '已置顶项目', role: 'img', 'aria-label': '已置顶项目' }, icon('pin')) : null,
        open ? null : projectBadge(summary)],
      menu: focused ? (x, y) => projectMenu(x, y, liveProject(project)) : null,
      actions: focused ? h('div.row-actions',
        typeof toggleProjectPin === 'function' ? h('button.icon-btn.project-pin-btn' + (isProjectPinned ? '.active' : ''), {
          type: 'button', tabindex: '-1',
          title: isProjectPinned ? '取消置顶项目' : '置顶项目',
          'aria-label': `${project.name}：${isProjectPinned ? '取消置顶项目' : '置顶项目'}`,
          onclick: (e) => { e.stopPropagation(); toggleProjectPin(liveProject(project)); },
        }, icon('pin')) : null,
        h('button.icon-btn.project-add', { type: 'button', tabindex: '-1', title: `新建工作区（项目菜单 ${MENU_KEY}）`, 'aria-label': `在 ${project.name} 中新建工作区`, onclick: (e) => { e.stopPropagation(); newWorkspace(project.id); } }, icon('plus')),
        h('button.icon-btn.row-more', { type: 'button', tabindex: '-1', title: `项目操作 (${MENU_KEY})`, 'aria-label': `${project.name}：项目操作`, 'aria-haspopup': 'menu', onclick: (e) => { e.stopPropagation(); const b = e.currentTarget.getBoundingClientRect(); projectMenu(b.left, b.bottom, liveProject(project)); } }, icon('more'))) : null,
    });
    // Fast path for collapsed projects when no search or status filter is active:
    // skip building/sorting/stringifying every descendant Workspace and Agent row.
    if (!open && !filtering) {
      const containsActive = focused && members.some((entry) => entry.ws.id === app.wsId);
      const summary = { waiting: 0, active: 0, errors: 0, queued: 0 };
      for (const entry of members) {
        const a = activityOf(entry.ws);
        summary.waiting += a.waiting; summary.active += a.active; summary.errors += a.errors; summary.queued += a.queued;
      }
      const collapsedKey = 'collapsed\0' + groupSig([focused, activeFilter, projectSigOf(project), ownMembers.length, containsActive, summary, hostSig]);
      const cached = collapsedKey !== null && groups.get(`${hostID}|${project.id}`);
      if (cached && cached.key === collapsedKey) {
        nextGroups.set(`${hostID}|${project.id}`, { key: collapsedKey, start: out.length, end: out.push(...cached.nodes) });
        count('patch.sidebarGroupKept');
        continue;
      }
      const groupStart = out.length;
      out.push(renderProjectRow(containsActive, summary));
      if (collapsedKey !== null) nextGroups.set(`${hostID}|${project.id}`, { key: collapsedKey, start: groupStart, end: out.length });
      continue;
    }
    const projectHit = !!needle && project.name.toLocaleLowerCase().includes(needle);
    const collapsed = collapsedWorkspaces(hostID);
    const decorate = (entry) => {
      const ws = entry.ws;
      const items = holdRows(holdKeyOf(hostID, ws.id), agentItems(ws, terminalsByWs.get(ws.id) || [], hostID, focused));
      const wsHit = !needle || ws.name.toLocaleLowerCase().includes(needle);
      const statusMatched = statusFiltering ? items.filter((it) => matchesStatusFilter(it, activeFilter)) : items;
      const query = !projectHit && !wsHit ? needle : '';
      const tasks = focused && showDelegates ? sidebarTasks(bgTasks(ws.id), items, { filter: activeFilter, needle: query }) : new Map();
      const hits = tasks.size
        ? items.filter((it) => tasks.has(it.run) || (matchesStatusFilter(it, activeFilter) && (!query || matchesAgent(it, query))))
        : query ? statusMatched.filter((it) => matchesAgent(it, query)) : statusMatched;
      // A nested workspace can belong to a different project than its parent.
      const origin = ws.projectId !== project.id ? projectMap.get(ws.projectId)?.name : '';
      return { entry, ws, items, wsHit, hits, tasks, origin, rowMeta: null };
    };
    let shown;
    if (!filtering) {
      let visibleEntries = visibleLineage(members, collapsed, false);
      const preDecorated = new Map();
      // Finish automatic expansion before deriving visibility or cache keys:
      // both the project and its cards must describe the state actually drawn.
      if (focused && open) {
        const curEntry = visibleEntries.find((e) => e.ws.id === app.wsId);
        if (curEntry && collapsed.has(curEntry.ws.id)) {
          const curDec = decorate(curEntry);
          preDecorated.set(curEntry.ws.id, curDec);
          if (justStarted(seenRows.bound(hostID).get(curEntry.ws.id), curDec.items)) {
            collapsed.delete(curEntry.ws.id); saveCollapsedWorkspaces(hostID);
            visibleEntries = visibleLineage(members, collapsed, false);
          }
        }
      }
      shown = visibleEntries.map((entry) => preDecorated.get(entry.ws.id) || decorate(entry));
    } else {
      const candidateMembers = activeFilter === 'pinned' && !isProjectPinned
        ? members.filter((e) => pinned.has(e.ws.id))
        : members;
      const decorated = candidateMembers.map(decorate);
      const matched = statusFiltering
        ? decorated.filter((d) => d.hits.length || d.tasks.size)
        : (!projectHit ? decorated.filter((d) => d.wsHit || d.hits.length || d.tasks.size) : decorated);
      // Finish automatic expansion before deriving visibility or cache keys:
      // both the project and its cards must describe the state actually drawn.
      const current = focused && open && matched.find((d) => d.ws.id === app.wsId);
      if (current && collapsed.has(current.ws.id) && visibleLineage([current.entry], collapsed, true).length && justStarted(seenRows.bound(hostID).get(current.ws.id), current.items)) {
        collapsed.delete(current.ws.id); saveCollapsedWorkspaces(hostID);
      }
      const visibleIDs = new Set(visibleLineage(matched.map((d) => d.entry), collapsed, true).map((entry) => entry.id));
      shown = matched.filter((d) => visibleIDs.has(d.ws.id));
      const pinnedProjectMatch = activeFilter === 'pinned' && isProjectPinned && (!needle || projectHit);
      if ((statusFiltering || (!projectHit && !pinnedProjectMatch)) && !shown.length) continue;
    }
    const containsActive = focused && members.some((entry) => entry.ws.id === app.wsId);
    const containsPicked = pickedOnHost && members.some((entry) => entry.ws.id === pickedAgent.ws);
    // Navigation selection is an input only where its Workspace is drawn. The
    // active Project also reads whether an Agent elsewhere suppresses its row.
    const navigationSig = containsActive || containsPicked
      ? [containsActive ? app.wsId : null, hostCurrentAgent, pickedOnHost ? pickedAgent.ws : (pickedAgent ? '*' : null)]
      : [null, null, null];
    // W8: a project whose rows would come out the same keeps last render's
    // nodes without building them again. The key is everything the rows below
    // read (a new kind of row must add its inputs here); a rename in progress
    // always rebuilds (its input holds state).
    // FT106-02: the repository hint arrives asynchronously; it is part of the group.
    const hint = focused && repoHints.get(project.id);
    const hintSig = hint && [hint.sig, hint.repos.length, hintsOff(hostID).has(project.id)];
    const summary = { waiting: 0, active: 0, errors: 0, queued: 0 };
    for (const entry of members) {
      const a = activityOf(entry.ws);
      summary.waiting += a.waiting; summary.active += a.active; summary.errors += a.errors; summary.queued += a.queued;
    }
    // FT129-03: the cache hint changes with time alone, so its text is an input.
    // Member snapshots have a stable identity; do not serialize all historical
    // executions just to discover that this group is unchanged. Other card
    // fields stay live (seen receipts can change them in place). Activity counts
    // managed Agents without a terminal, which have no item of their own.
    for (const d of shown) {
      const { entry, ws, items, wsHit, hits } = d;
      if (focused && renaming?.id === ws.id) { d.key = null; continue; }
      const workspaceOpen = !collapsed.has(ws.id) || filtering;
      const agentOpen = items.length > 0 && workspaceOpen;
      const rowMeta = new Map();
      const groupItems = new Array(items.length);
      const cacheTexts = new Array(items.length);
      const itemWords = new Array(items.length);
      const navSigs = navExtras.length && agentOpen ? new Array(items.length) : null;
      for (let i = 0; i < items.length; i++) {
        const it = items[i];
        const gi = sidebarGroupItem(it, { showDelegates });
        const ct = rowCacheText(it);
        const wd = rowWord(it);
        const ag = rowAge(it);
        const ind = sidebarRowIndicator(it);
        const tr = rowTrailingSignal({ word: wd, cache: ct, indicator: ind, age: ag });
        const nx = navSigs ? navExtraItemSig(it, ws.id) : null;
        const pv = previewFor(ws, it, hostID, now);
        rowMeta.set(it, { gi, ct, wd, ag, ind, tr, nx, pv });
        if (navSigs) navSigs[i] = nx;
        groupItems[i] = gi;
        cacheTexts[i] = ct;
        itemWords[i] = [wd?.text || '', ag, ind, tr?.text || '', tr?.tone || '', rowModel(it), showDelegates && subagentAgeSig(it)];
      }
      d.rowMeta = rowMeta;
      const taskSig = [...d.tasks].map(([run, list]) => [run, list.length, list.slice(0, VISIBLE_TASKS).map(taskSigOf)]);
      d.key = groupSig([focused, showDelegates, needle, activeFilter, projectHit, navigationSig, hostSig, project.path, project.name, d.origin,
        wsSigOf(ws), pinned.has(ws.id), entry.depth, entry.childIds, fresh.has(ws.id), groupItems, navSigs, cacheTexts, itemWords, taskSig, wsHit, hits.length, collapsed.has(ws.id), activityOf(ws),
        focused && ws.id === app.wsId && !filtering ? sshDrops() : null,
        // FT30-01: the row's operation badge (git status, current workspace only).
        focused && ws.id === app.wsId ? opsOf(app.git, ws.roots.map((r) => r.path)).map((x) => [x.root, opText(x.op)]) : null,
        focused && ws.id === app.wsId ? sparseRoots(app.git, ws.roots.map((r) => r.path)) : null, restoreWaiting(ws, hostID, focused)]);
    }
    const headKey = shown.some((d) => d.key === null)
      ? null
      : groupSig([focused, projectSigOf(project), ownMembers.length, open, needle, activeFilter, projectHit, navigationSig, hostSig, hintSig, summary]);
    const groupId = `${hostID}|${project.id}`;
    const groupKey = headKey === null ? null : headKey + '\0' + shown.map((d) => d.key).join('\0');
    const cached = groupKey !== null && groups.get(groupId);
    if (cached && cached.key === groupKey) {
      if (open) {
        const cachedCards = new Map();
        for (const node of cached.nodes) if (node.dataset?.wsCard) cachedCards.set(node.dataset.wsCard, node);
        for (const d of shown) {
          const { ws, items, wsHit, hits } = d;
          if (items.length > 0 && (!collapsed.has(ws.id) || filtering)) {
            const visible = statusFiltering || (needle && !projectHit && !wsHit) ? hits : items;
            drawnItems.push(...visible);
            const card = cachedCards.get(ws.id);
            if (card) for (const item of visible) previewSyncs.push({ card, item, ws, hostID, pv: d.rowMeta?.get(item)?.pv });
          }
        }
      }
      nextGroups.set(groupId, { key: groupKey, start: out.length, end: out.push(...cached.nodes) });
      count('patch.sidebarGroupKept');
      continue;
    }
    const groupStart = out.length;
    out.push(renderProjectRow(containsActive, summary));
    if (!open) { if (groupKey !== null) nextGroups.set(groupId, { key: groupKey, start: groupStart, end: out.length }); continue; }
    const hintRow = hint && repoHintRow(project, hostID, hint);
    if (hintRow) out.push(hintRow);
    if (!ownMembers.length && focused) out.push(h('div.project-empty', h('button.btn.sm', { type: 'button', onclick: () => newWorkspace(project.id) }, icon('plus'), '添加工作区')));
    for (const { entry, ws, items, wsHit, hits, tasks, key, rowMeta, origin } of shown) {
      const a = activityOf(ws);
      // Focus only narrows requirement navigation; an empty focus is
      // shown as one compact "add repository" action on the selected row.
      const focus = focusPaths(ws);
      const unfocused = focus.length === 0;
      const hostAgentsHydrated = focused || items.length > 0 || agentTerminalCache.bound(hostID).has('all') || !!agentsByWsFor(hostID, false)?.has(ws.id);
      if (hostAgentsHydrated) seenRows.bound(hostID).set(ws.id, new Set(items.map((it) => it.terminalId)));
      const workspaceOpen = !collapsedWorkspaces(hostID).has(ws.id) || filtering;
      const agentOpen = items.length > 0 && workspaceOpen;
      const visible = statusFiltering || (needle && !projectHit && !wsHit) ? hits : items;
      const previous = cards.get(`${hostID}|${ws.id}`);
      // Keep unchanged workspaces before allocating their rows. This cache is
      // carried by the mounted card, so removed/hidden cards retain no history.
      if (key !== null && previous?._sidebarKey === key) {
        previous._sidebarGroup = groupId;
        if (agentOpen) {
          drawnItems.push(...visible);
          for (const item of visible) previewSyncs.push({ card: previous, item, ws, hostID, pv: rowMeta?.get(item)?.pv });
        }
        out.push(previous); count('patch.sidebarWorkspaceKept'); continue;
      }
      const agentCurrent = agentOpen && focused && ws.id === app.wsId && !!hostCurrentAgent && visible.some((it) => it.terminalId === hostCurrentAgent);
      const itemInd = (it) => rowMeta?.get(it)?.ind ?? sidebarRowIndicator(it);
      const wsStatus = a.waiting ? 'waiting' : a.errors ? 'error' : a.active ? 'working' : a.queued ? 'queued' : items.some((it) => itemInd(it) === 'unread-done') ? 'unread-done' : items.some((it) => it.status === 'done') ? 'seen' : null;
      // FT30-01: git status is read for the current workspace only.
      const opRoots = focused && ws.id === app.wsId ? ws.roots.map((r) => r.path) : [];
      const ops = opsOf(app.git, opRoots);
      // 2026-11: a partial (sparse) checkout is named on the workspace card.
      // app.git holds the roots whose status was read (the tree's rows).
      const sparse = focused && ws.id === app.wsId ? sparseRoots(app.git, ws.roots.map((r) => r.path)) : [];
      const toRestore = restoreWaiting(ws, hostID, focused);
      const wsDirectoryName = (ws.path ? basename(ws.path) : '') || ws.path || '';
      const cardRows = [];
      const working = sessionMode ? items.filter(it => { const ind = itemInd(it); return ind === 'working' || ind === 'background'; }).length : 0;
      const activityTitle = working ? `${working} 个进行中，共 ${items.length} 个会话` : '';
      const disclosure = items.length ? stamp(h('button.ws-agents-toggle', {
        type: 'button', tabindex: sessionMode ? '-1' : undefined, title: activityTitle,
        'aria-label': `${agentOpen ? '收起' : '展开'} ${items.length} 个 Agent${working ? `，${working} 个进行中` : ''}`, 'aria-expanded': String(agentOpen),
        dataset: { key: `agents:${rid('ws', ws.id)}` },
        onclick: () => toggleWorkspace(ws.id, hostID),
      }, h(working ? 'span.ws-agents-working' : 'span', working && working < items.length ? `${working}/${items.length}` : String(items.length)),
      sessionMode ? null : icon('chevron')), working, items.length, agentOpen) : null;
      cardRows.push(row({
        sig: [hostID, focused, wsSigOf(ws), entry.depth],
        id: rid('ws', ws.id), host: multi ? hostID : null, ws: ws.id, lvl: 1 + entry.depth, cls: 'ws-row' + (entry.hasChildren ? ' has-children' : '') + (fresh.has(ws.id) ? ' fresh' : '') + (items.some((it) => it.unread) ? ' unread' : ''), selected: focused && ws.id === app.wsId && !agentCurrent && !pickedAgent,
        expanded: (items.length || tasks.size || entry.hasChildren) ? workspaceOpen : undefined,
        label: [ws.name, showHost && view.name, origin, ws.status && `人工状态 ${workspaceStatusLabel(ws.status)}`, hasDetails(ws.details) && detailsText(ws.details), entry.hasChildren && `${entry.childIds.length} 个直接子工作区`, unfocused && '尚未添加仓库', items.length && `${items.length} 个 Agent`, a.label, ...ops.map((x) => opText(x.op)), sparse.length && sparseLabel(sparse), toRestore && pendingText(toRestore)].filter(Boolean).join('，'),
        title: [ws.name, showHost && view.name, origin, `关注仓库：${focus.length} 个`, ws.roots.filter((r) => !r.linked && !r.external).map((r) => r.path).join('\n')].filter(Boolean).join('\n'),
        kids: [
          sessionMode ? h('span.ws-folder', { 'aria-hidden': 'true' }, icon('folder')) : null,
          statusEl(wsStatus || 'idle'),
          h('div.ws-identity', { ondblclick: focused ? (e) => { e.preventDefault(); e.stopPropagation(); if (!e.target.closest('input')) renameWorkspace(liveWs(ws)); } : undefined, title: focused ? '双击重命名工作区' : undefined }, workspaceName(ws, hostID)),
          workspaceStatusMark(ws),
          pinned.has(ws.id) ? h('span.ws-pin', { title: '已固定到顶部', role: 'img', 'aria-label': '已固定到顶部' }, icon('pin')) : null,
          hasDetails(ws.details) ? h('span.ws-detail-mark', { title: detailsText(ws.details), 'aria-hidden': 'true' }, icon('file')) : null,
          ops.length ? gitOpBadge(opRoots, { compact: true }) : null,
          sparse.length ? h('span.ws-sparse', { title: sparseTitle(sparse) }, sparseLabel(sparse)) : null,
          a.waiting ? h('span.needs-you', `${a.waiting} 等你回答`) : null,
          toRestore ? h('span.count-pill.restore-pending', { title: `上次有 ${toRestore} 个终端/Agent 待恢复，点击切过去恢复` }, pendingText(toRestore)) : null,
          sessionMode && showHost ? h('span.ws-host-pill', { title: view.name, dataset: { hostKind: view.kind } }, view.kind === 'remote' ? '远程' : '本地') : null,
          sessionMode ? disclosure : null,
          h('button.ws-compose', { type: 'button', tabindex: '-1', title: `在「${ws.name}」新建会话`, 'aria-label': `${ws.name}：新会话`,
            onpointerenter: (e) => {
              if (!isFocusedWs(ws)) { e.currentTarget.title = `在「${ws.name}」新建会话`; return; }
              const path = hooks.sessionDirectory();
              e.currentTarget.title = [`在「${ws.name}」新建会话  ${shortcutOf('newSession')}`, path].filter(Boolean).join('\n');
            },
            onclick: (e) => { e.stopPropagation(); composeIn(ws, hostID); } }, icon('plus')),
        ],
        // FT58-03: a pointer click goes to work (the keyboard into the
        // terminal); Enter while browsing the tree (a click with detail 0)
        // keeps the keyboard in the sidebar.
        onClick: (e) => { hooks.pick(ws.id, null, hostID, { focus: !!e?.detail }); },
        onToggle: (items.length || tasks.size || entry.hasChildren) ? () => toggleWorkspace(ws.id, hostID) : null,
        menu: focused ? (x, y) => wsMenu(x, y, liveWs(ws)) : null,
        actions: focused ? h('div.row-actions',
          h('button.icon-btn.ws-focus', { type: 'button', tabindex: '-1', title: `${unfocused ? '添加仓库' : '管理关注仓库'}（工作区菜单 ${MENU_KEY}）`, 'aria-label': `${ws.name}：${unfocused ? '添加仓库' : '管理关注仓库'}`, onclick: (e) => { e.stopPropagation(); openFocusPicker(liveWs(ws)); } }, icon(unfocused ? 'folderPlus' : 'folderOpen')),
          h('button.icon-btn.row-more', { type: 'button', tabindex: '-1', title: `工作区操作 (${MENU_KEY})`, 'aria-label': `${ws.name}：工作区操作`, 'aria-haspopup': 'menu', onclick: (e) => { e.stopPropagation(); const b = e.currentTarget.getBoundingClientRect(); wsMenu(b.left, b.bottom, liveWs(ws)); } }, icon('more'))) : null,
      }));
      const directory = ws.path !== project.path && wsDirectoryName !== project.name && wsDirectoryName !== ws.name ? wsDirectoryName : '';
      const detail = origin || directory;
      if (detail) cardRows.push(stamp(h('div.ws-meta',
        h('span', { title: ws.path }, detail)), ws.path, detail));
      if (!sessionMode && disclosure) cardRows.push(disclosure);
      if (focused && ws.id === app.wsId && !filtering) cardRows.push(...sshDropRows(ws));
      const previousRows = new Map([...(previous?.querySelectorAll('.agent-row') || [])].map((r) => [r.dataset.id, r]));
      const previousSublists = showDelegates ? new Map([...(previous?.querySelectorAll('.agent-sublist') || [])].map((n) => [n.dataset.sublistFor, n])) : null;
      const builtRows = new Map();
      if (agentOpen) for (const item of visible) {
        drawnItems.push(item);
        const selected = (pickedOnHost ? pickedAgent.ws === ws.id : (focused && ws.id === app.wsId)) && item.terminalId === hostCurrentAgent;
        const preview = showDelegates && delegatePreview(item, item.run && tasks.get(item.run), filtering);
        const badge = item.agent?.leader ? preview?.total || 0 : 0;
        const rowEl = agentRowEl(ws, item, 2 + entry.depth, selected, previousRows.get(`agent:${item.terminalId}`), rowMeta?.get(item), badge, multi ? hostID : null);
        builtRows.set(item.terminalId, rowEl);
        cardRows.push(rowEl);
        if (!preview) continue;
        const { view, visible, total } = preview;
        const count = badge ? 0 : total;
        if (view?.items.length) cardRows.push(agentSublistEl(ws, item, previousSublists.get(item.terminalId), view, visible.length ? 0 : count));
        if (visible.length) cardRows.push(...taskRows(ws, visible, 3 + entry.depth, count));
      }
      if (workspaceOpen && tasks.has('')) {
        const list = tasks.get('');
        cardRows.push(...taskRows(ws, list.slice(0, VISIBLE_TASKS), 2 + entry.depth, list.length));
      }
      const card = stamp(h('div.ws-card', { role: 'presentation', dataset: { wsCard: ws.id, wsCardHost: hostID, active: String(focused && ws.id === app.wsId), lineageDepth: String(entry.depth), parent: ws.parentId || '' }, style: { '--lineage-depth': entry.depth } }),
        hostID, wsSigOf(ws), focused && ws.id === app.wsId, cardRows.map((r) => r._sig));
      card._sidebarKey = key;
      card._sidebarGroup = groupId;
      card._agentRows = builtRows;
      // Some children already belong to the mounted card. Keep them attached
      // until render assigns tab stops and patchChildren places the final list.
      card._sidebarChildren = cardRows;
      if (agentOpen) {
        const mounted = previous || card;
        for (const item of visible) previewSyncs.push({ card: mounted, item, ws, hostID, pv: rowMeta?.get(item)?.pv });
      }
      out.push(card);
    }
    if (groupKey !== null) nextGroups.set(groupId, { key: groupKey, start: groupStart, end: out.length });
  }
}
// ---------- FT106-02: repositories inside a folder-only project ----------
const repoHints = new HostScopedMap(); // project id → {sig, repos}
const REPO_HINT_OFF = 'loom.sidebar.repoHint.off';
const hintsOff = hostID => sidebarSet(REPO_HINT_OFF, hostID);
async function refreshRepoHints() {
  const hostID = activeHostID(), hostApi = apiFor(hostID);
  const hints = repoHints.bound(hostID), hidden = hintsOff(hostID);
  const activeProjectIds = new Set((app.projects || []).map((p) => p.id));
  for (const id of [...hints.keys()]) if (!activeProjectIds.has(id)) hints.delete(id);
  for (const p of app.projects) {
    const folders = hidden.has(p.id) ? [] : repoHintFolders(p);
    if (!folders.length) { if (hints.delete(p.id) && hostFocused(hostID)) renderSoon(); continue; }
    const sig = folders.join('\n');
    if (hints.get(p.id)?.sig === sig) continue;
    const entry = { sig, repos: [] };
    hints.set(p.id, entry);
    for (const f of folders) {
      try { entry.repos.push(...((await hostApi.browse(f, { repos: true }))?.repos || [])); } catch { /* unreadable folder: nothing to offer */ }
    }
    if (hints.get(p.id) === entry && hostFocused(hostID)) renderSoon();
  }
}
// The picker and the write may outlive a host switch. Only the original
// host's workspaces can supply the existing focus paths for the update.
async function addReposToProject(p, paths, hostID) {
  const hostApi = apiFor(hostID);
  const folders = new Set(repoHintFolders(p));
  const { selectedRoots } = await hostApi.addProjectRoots(p.id, paths);
  const workspaces = hostFocused(hostID) ? app.workspaces : await hostApi.workspaces();
  for (const ws of workspaces) {
    if (ws.projectId !== p.id) continue;
    const focus = focusPaths(ws);
    if (focus.some(f => folders.has(f))) await hostApi.updateWorkspace(ws.id, { focus: [...new Set([...focus, ...selectedRoots])] });
  }
  if (hostFocused(hostID)) await refreshProjectViews();
  return selectedRoots;
}
export async function chooseProjectRepos(p) {
  const hostID = p.hostID || activeHostID();
  const folders = repoHintFolders(p);
  const paths = await pickFolder({ title: `选择要加入「${p.name}」的仓库`, start: folders[0] || p.path, multi: true, hostID });
  if (!paths?.length) return;
  try { const added = await addReposToProject(p, paths, hostID); toast(`已加入 ${added.length} 个目录`); }
  catch (e) { toastError('加入失败：', e); }
}
function repoHintRow(p, hostID, hint) {
  const hidden = hintsOff(hostID);
  if (!hint.repos.length || hidden.has(p.id) || !repoHintFolders(p).length) return null;
  const n = hint.repos.length;
  const all = async () => {
    try { await addReposToProject(p, hint.repos.map((r) => r.path), hostID); toast(`已加入 ${n} 个仓库`); }
    catch (e) { toastError('加入失败：', e); }
  };
  const off = () => { hidden.add(p.id); store.set(storageSlot(REPO_HINT_OFF, hostID), [...hidden]); render(); };
  return stamp(h('div.project-repo-hint', { role: 'note', style: { '--lvl': 1 }, title: hint.repos.map((r) => r.path).join('\n') },
    icon('repo'), h('span.nm', repoHintText(n)),
    h('span.project-repo-hint-acts',
      h('button.btn.sm', { type: 'button', onclick: (e) => { e.stopPropagation(); all(); } }, '加入全部'),
      h('button.btn.sm', { type: 'button', onclick: (e) => { e.stopPropagation(); chooseProjectRepos(p); } }, '选择…'),
      h('button.btn.sm', { type: 'button', onclick: (e) => { e.stopPropagation(); off(); } }, '不再提示'))),
  hostID, p.id, hint.sig, n);
}

// What events call: a burst of Agent/terminal changes rebuilds the tree once.
export const renderSoon = soon(() => render());

// FT66-02: several panes lost their ssh at once (lid closed, network
// changed): one row says so and reconnects them all; one pane alone has its
// own banner only. Nothing reconnects without the click.
function sshDropRows(ws) {
  const drops = sshDrops();
  if (drops.length < 2) return [];
  const hosts = [...new Set(drops.map((d) => d.host))].join('、');
  return [row({
    sig: [ws.id, drops.map((d) => d.id).join()], id: 'sshdrops:' + ws.id, ws: ws.id, lvl: 2, cls: 'ssh-drops-row',
    label: `${drops.length} 个 ssh 已断开（${hosts}），打开第一个`, title: `已断开：${hosts}\n「全部重连」在各自的本地 shell 里重新执行断开前的 ssh 命令`,
    kids: [icon('warn', 'ic'), h('span.nm', `${drops.length} 个 ssh 已断开`)],
    onClick: () => focusTerminal(drops[0].id),
    actions: h('div.row-actions', h('button.btn.sm', { type: 'button', 'aria-label': `全部重连 ${drops.length} 个 ssh`, onclick: (e) => { e.stopPropagation(); reconnectAllSsh(); } }, '全部重连')),
  })];
}

function agentItems(ws, terminals = agentTerminals(), hostID = ws.hostID || activeHostID(), focused = hostFocused(hostID)) {
  const managed = agentsByWsFor(hostID, focused)?.get(ws.id) || [];
  const rows = agentRows(ws.id, managed, terminals);
  const tags = agentNameTags(ws.id, rows, { cli: cliLabel, clock: startClock });
  for (const r of rows) r.nameTag = tags.get(r.terminalId) || '';
  if (focused) setRunTags(ws.id, tagsByRun(rows, tags));
  return rows;
}
const agentTitle = (item) => rowTitle(item, cliLabel);
// Preview content is read from this row's own host-bound summary/terminal;
// a same-id card or terminal stamped with another host yields nothing.
function previewFor(ws, item, hostID, now = Date.now()) {
  const card = item?.managed ? item.agent : null;
  const host = ws?.hostID || hostID || '';
  const trusted = (!card?.hostID || !host || sameHostID(card.hostID, host))
    && (!item?.hostID || !host || sameHostID(item.hostID, host));
  return agentPreview(item, { trusted, now });
}
// FT129-03: a waiting row says when its prompt cache goes cold (≤ 5 min).
const rowCacheText = (item) => item.managed ? cacheSoonText(item.status, item.agent?.usage?.cache?.expiresAt) : '';
// Only explicit aliases shorten a reported model; unrecognised IDs stay exact.
const SIDEBAR_MODELS = {
  'gpt-6.1-sol': '6.1 sol', 'gpt-6.2-sol': '6.2 sol', 'gpt-6-astra': 'astra', 'gpt-6.3-astra': '6.3 astra',
  'claude-opus-4-1': 'opus 4.1', 'claude-opus-4-5': 'opus 4.5',
  'claude-opus-4-6': 'opus 4.6', 'claude-sonnet-4-5': 'sonnet 4.5',
  'claude-sonnet-4-6': 'sonnet 4.6', 'claude-sonnet-5-5': 'sonnet 5.5',
  'claude-haiku-4-5': 'haiku 4.5',
};
function agentRowEl(ws, item, lvl, selected = false, previous = null, pre = null, total = 0, host = null) {
  const sessionMode = app.settings?.workspaceMode === 'session';
  const showDelegates = !sessionMode;
  const gi = pre ? pre.gi : sidebarGroupItem(item, { showDelegates });
  const cache = pre ? pre.ct : rowCacheText(item);
  const word = pre ? pre.wd : rowWord(item);
  const age = pre ? pre.ag : rowAge(item);
  const indicator = pre ? pre.ind : sidebarRowIndicator(item);
  const trailing = pre ? pre.tr : rowTrailingSignal({ word, cache, indicator, age });
  const nx = pre ? pre.nx : navExtraItemSig(item, ws.id);
  const key = groupSig([ws.id, ws.hostID || '', host || '', showDelegates, gi, lvl, selected, total, cache, word?.text || '', age, indicator, trailing?.text || '', trailing?.tone || '', nx]);
  if (key !== null && previous?._sidebarKey === key) { count('patch.sidebarAgentKept'); return previous; }
  const title = agentTitle(item);
  const parts = titleParts(title);
  const topic = topicParts(parts.topic);
  const managed = item.managed;
  const stamp = fullText(item.at);
  // UD-02: an ended Agent says why in one short word; the sentence is in the
  // tooltip. UD-09: a fork that never started says so instead and offers a
  // retry with the same context.
  const early = managed ? earlyEnd(item.agent) : null;
  const end = early || (managed ? endReason(item.agent) : null);
  const extra = (item.run || item.terminalId) ? navExtras.map((fn) => fn(navExtraArg(item, ws.id))).filter(Boolean) : [];
  // FT68-01: the run's own status hook fails, so the state shown may be stale.
  const hook = managed ? item.agent?.hookFailure : null;
  // Keep workflow progress in the complete row description.
  const run = showDelegates && runningWorkflows(managed ? item.agent?.workflows : item.workflows)[0];
  const bgCount = managed ? (item.agent?.backgroundCommands || 0) : (item.backgroundCommands || 0);
  const tag = item.nameTag || '';
  const model = item.model || '';
  const modelText = Object.hasOwn(SIDEBAR_MODELS, model) ? SIDEBAR_MODELS[model] : model;
  const engine = cliLabel(item.engine === 'other' ? item.profile : item.engine || item.profile) || 'Agent';
  const plan = planOf({ plan: item.agent?.plan });
  const lead = showDelegates ? leadBadge(item.agent) : null;
  const countText = total || lead?.count;
  const leadTitle = total && total !== lead?.count ? `共 ${total} 项，侧栏显示前 ${VISIBLE_TASKS} 项，查看完整列表` : lead?.title;
  // Keep the existing detail formatters, without competing with the name.
  const hasBg = (item.status === 'done' || item.status === 'interrupted') && bgCount > 0;
  const hostByWs = ws.hostID && typeof app.agentsByWs?.bound === 'function' ? app.agentsByWs.bound(ws.hostID) : undefined;
  const details = [
    cache, hasBg ? `后台 ${bgCount} 个命令` : '',
    item.handed ? handedText(item.agent.handedTo) : '', riskyTip(item.agent?.risky),
    run && workflowLine(run).title, scheduledText(item.scheduled),
    terminalContinueText(item.terminalContinue),
    managed && wakeupOf(item.agent) ? stateLabel(item.agent) : '',
    plan && chipLabel(plan), continueChip(item.agent?.continue || liveCard(item.run, hostByWs)?.continue),
    ...extra.map((x) => x.label),
  ].map((x) => typeof x === 'string' ? x : x?.title || x?.textContent).filter(Boolean);
  const status = [item.stateText || '状态未知', word?.text, age && `状态已持续 ${age}`].filter(Boolean).join('，');
  const ariaBase = [title, tag, engine, model || '模型未知', leadTitle, status, ...details, hook && HOOK_FAILURE_TEXT, end?.long, stamp, !managed && '手动启动'].filter(Boolean);
  const titleBase = [taggedName(title, tag), `${engine} · ${model || '模型未知'}`, leadTitle, status, ...details, ...(showDelegates ? childRunLines(managed ? item.agent : item) : []), hook && `${HOOK_FAILURE_TEXT}\n${hookFailureTitle(hook, fullText)}`, end?.long, managed ? '' : '手动启动', stamp].filter(Boolean);
  const titleNode = h('span.nm.agent-title' + (tag ? '.tagged' : ''),
    parts.type ? h('span.agent-title-field', parts.type) : null,
    parts.type ? h('span.agent-title-sep', ' | ') : null,
    h('span.agent-title-topic', h('span.agent-title-lead', topic.lead), topic.tail ? h('span.agent-title-tail', topic.tail) : null),
    tag ? h('span.agent-title-tag', '· ' + tag) : null);
  // One-line preview + latest-task hint under the name. Both nodes are always
  // present but hidden when empty, and sync in place after a cached render so
  // a new reply/activity never rebuilds rows under the pointer (no height jump).
  const hintEl = h('span.agent-hint', { hidden: true });
  const previewTextEl = h('span.agent-preview-text');
  const previewMetaEl = h('span.agent-preview-meta');
  const previewEl = h('span.agent-preview', { hidden: true }, previewTextEl, previewMetaEl);
  const mainNode = h('span.agent-main', titleNode, hintEl, previewEl);
  const timer = item.scheduled?.count ? scheduledChip({
    run: item.run, terminal: item.terminalId, scheduled: item.scheduled, compact: true,
  }, ws.hostID) : null;
  const trailingTitle = trailing ? (age && trailing.tone !== 'age' ? `${trailing.text} · ${age}` : trailing.text) : '';
  const node = row({
    sig: host ? [host, agentRowSig(ws.id, item)] : agentRowSig(ws.id, item), id: `agent:${item.terminalId}`, host, ws: ws.id, kind: 'agent', lvl, cls: 'agent-row' + (managed ? '' : ' unmanaged') + (item.terminalContinue ? ' has-terminal-continue' : '') + (item.unread ? ' unread' : '') + (indicator === 'unread-done' ? ' is-unread-done' : '') + (item.handed ? ' handed' : '') + (item.status === 'working' || indicator === 'background' ? ' is-working' : ''),
    selected,
    label: ariaBase.join('，'),
    title: titleBase.join('\n'),
    kids: [statusEl(indicator, { sm: true, label: status }),
      cliLogo(item.profile, item.engine),
      mainNode,
      item.status === 'working' && modelText ? h('span.agent-model', { title: model }, modelText) : null,
      timer,
      trailing && !(timer && trailing.tone === 'age') ? h('span.agent-trailing', { dataset: { tone: trailing.tone }, title: trailingTitle }, trailing.text) : null,
      managed && lead ? h('button.agent-team-entry', {
        type: 'button', tabindex: '-1', title: `查看子代理：${title}\n${leadTitle}\n${status}`, 'aria-label': `查看子代理：${title}，${leadTitle}，${status}`,
        onclick: (e) => { e.stopPropagation(); openDelegates(ws, item); },
      }, icon('agents'), countText ? h('span.agent-team-count', { 'aria-hidden': 'true' }, countText > 99 ? '99+' : countText) : null) : null,
      ...extra.map((x) => x.node)],
    onClick: (e) => {
      if (!app.settings.sidebarFollowOnPress && e?.detail === 1) {
        pickedAgent = { host: ws.hostID || (typeof activeHostID === 'function' ? activeHostID() : ''), ws: ws.id, id: item.terminalId };
        render();
        return;
      }
      pickedAgent = null;
      openAgentRow(ws, item);
    },
    menu: (x, y) => agentMenu(x, y, ws, item, title),
    noMore: true,
  });
  const syncPreview = (info = {}) => {
    const hintText = info.hint || '';
    if (hintText) {
      if (hintEl.getAttribute('hidden') !== null) hintEl.removeAttribute('hidden');
      if (hintEl.textContent !== hintText) hintEl.textContent = hintText;
      const hintTitle = `最近任务：${info.hintFull || hintText}`;
      if (hintEl.getAttribute('title') !== hintTitle) hintEl.setAttribute('title', hintTitle);
    } else {
      if (hintEl.getAttribute('hidden') === null) hintEl.setAttribute('hidden', '');
      if (hintEl.textContent !== '') hintEl.textContent = '';
      if (hintEl.getAttribute('title') !== null) hintEl.removeAttribute('title');
    }
    const pvText = info.text || '';
    const pvMeta = info.meta || '';
    const hasPreview = !!(pvText || pvMeta);
    if (hasPreview) {
      if (previewEl.getAttribute('hidden') !== null) previewEl.removeAttribute('hidden');
    } else if (previewEl.getAttribute('hidden') === null) previewEl.setAttribute('hidden', '');
    const kind = info.kind || '';
    if ((previewEl.dataset.kind || '') !== kind) previewEl.dataset.kind = kind;
    const unread = info.unreadReplies > 0 ? '1' : '0';
    if ((previewEl.dataset.unread || '') !== unread) previewEl.dataset.unread = unread;
    if (pvText) {
      if (previewTextEl.getAttribute('hidden') !== null) previewTextEl.removeAttribute('hidden');
      if (previewTextEl.textContent !== pvText) previewTextEl.textContent = pvText;
    } else {
      if (previewTextEl.getAttribute('hidden') === null) previewTextEl.setAttribute('hidden', '');
      if (previewTextEl.textContent !== '') previewTextEl.textContent = '';
    }
    if (pvMeta) {
      if (previewMetaEl.getAttribute('hidden') !== null) previewMetaEl.removeAttribute('hidden');
      if (previewMetaEl.textContent !== pvMeta) previewMetaEl.textContent = pvMeta;
    } else {
      if (previewMetaEl.getAttribute('hidden') === null) previewMetaEl.setAttribute('hidden', '');
      if (previewMetaEl.textContent !== '') previewMetaEl.textContent = '';
    }
    const pvTitle = info.full || info.text || info.meta || '';
    if (pvTitle) {
      if (previewEl.getAttribute('title') !== pvTitle) previewEl.setAttribute('title', pvTitle);
    } else if (previewEl.getAttribute('title') !== null) previewEl.removeAttribute('title');
    const cueAria = [info.hintFull ? `最近任务：${info.hintFull}` : '', info.full || info.text || '', info.meta].filter(Boolean);
    const label = [...ariaBase, ...cueAria].filter(Boolean).join('，');
    if (node.getAttribute('aria-label') !== label) node.setAttribute('aria-label', label);
    const tip = [...titleBase, ...cueAria].filter(Boolean).join('\n');
    if (node.getAttribute('title') !== tip) node.setAttribute('title', tip);
  };
  const pv = pre?.pv || previewFor(ws, item, host || ws.hostID || '', Date.now());
  node._previewSync = syncPreview;
  syncPreview(pv);
  node._sidebarKey = key;
  return node;
}

async function openDelegates(ws, item) {
  const seq = ++navSeq;
  const intent = beginNavigation();
  try { await hooks.pick(ws.id, item.context || null, ws.hostID, { intent }); }
  catch (e) { toastError('打开子代理失败：', e); return; }
  if (seq !== navSeq || !intent() || !isFocusedWs(ws)) return;
  bus.emit('show-delegates', { run: item.run, terminal: item.terminalId, intent });
}

const RETRY_FORK = '用同样的上下文重试';

const taskSigOf = (t) => [t.id, t.name, t.state, t.outcome, rowDetail(t)];

// The search result or a blocked task always gets a slot. Otherwise show
// at least one task alongside active native members when both are present.
function delegatePreview(item, list, filtering) {
  const tasks = list ? list.slice(0, VISIBLE_TASKS) : [];
  const reserved = filtering || !tasks.length ? tasks.length : Math.max(1, tasks.filter(t => t.outcome === 'blocked').length);
  const view = projectSubagents(item, { limit: VISIBLE_TASKS - reserved });
  if (!view && !tasks.length) return null;
  const rows = view?.items.length || 0;
  const total = rows + (view?.hiddenCount || 0) + (list?.length || 0);
  return { view, visible: tasks.slice(0, VISIBLE_TASKS - rows), total: total > VISIBLE_TASKS ? total : 0 };
}

const taskTotal = n => n > VISIBLE_TASKS ? h('span.task-total', `共 ${n} 项`) : null;

function taskRows(ws, visible, level, total) {
  return visible.map((t, i) => {
    const count = i === visible.length - 1 ? total : 0;
    const title = rowDetail(t);
    const state = rowState(t);
    const tone = rowTone(t);
    const rowLvl = level + (Number.isInteger(t.depth) && t.depth > 1 ? Math.min(2, t.depth - 1) : 0);
    return row({
      id: `task:${t.id}`, kind: 'task', ws: ws.id, lvl: rowLvl, cls: 'session-task task-' + tone,
      title, label: `后台任务 ${t.name}，${state}，查看执行过程`, sig: [ws.hostID, ws.id, taskSigOf(t), count],
      kids: [h('span.task-name', t.name || t.id),
        t.state === 'running' && !t.autoRound ? statusEl('working', { sm: true, label: state }) : h('span.task-state', state),
        taskTotal(count)],
      onClick: async () => {
        const intent = beginNavigation();
        if (!isFocusedWs(ws)) await hooks.pick(ws.id, null, ws.hostID, { intent });
        if (intent() && isFocusedWs(ws)) openBgTask(t.id);
      },
    });
  });
}

function agentSublistEl(ws, item, previous, view, total) {
  const ownerTitle = agentTitle(item);
  const key = groupSig([ws.id, ws.hostID || '', item.terminalId, item.run, item.context, ownerTitle, view, total]);
  if (key !== null && previous?._sidebarKey === key) { count('patch.sidebarSublistKept'); return previous; }
  const children = [];
  for (const entry of view.items) {
    if (entry.kind === 'workflow') {
      children.push(h('div.subagent-row.subagent-wf-row', {
        title: entry.title,
        dataset: { key: `subwf:${item.terminalId}:${entry.id || entry.label}`, subKind: 'workflow' },
      },
        statusEl(entry.status, { sm: true }),
        h('span.subagent-name', entry.label),
        entry.meta ? h('span.subagent-meta', entry.meta) : null));
    } else {
      const cls = 'div.subagent-row' + (entry.status === 'waiting' ? '.subagent-waiting' : entry.status === 'error' ? '.subagent-error' : '');
      children.push(h(cls, {
        title: entry.title,
        style: entry.indent ? { '--sub-indent': entry.indent } : undefined,
        dataset: { key: `subagent:${item.terminalId}:${entry.id || entry.label}`, subKind: 'subagent', ...(entry.id ? { memberId: entry.id } : {}) },
      },
        statusEl(entry.status, { sm: true }),
        h('span.subagent-name', entry.label, entry.description ? h('span.subagent-desc', ' · ' + entry.description) : null),
        entry.meta ? h('span.subagent-meta', entry.meta) : null));
    }
  }
  if (total) children.at(-1).append(taskTotal(total));
  const node = stamp(h('div.agent-sublist', {
    role: 'group',
    'aria-label': `${ownerTitle} 子 Agent 与工作流`,
    dataset: { sublistFor: item.terminalId },
    onclick: (e) => {
      if (!e.target?.closest?.('.subagent-row') || rowDragEnded()) return;
      navSeq++;
      if (!app.settings.sidebarFollowOnPress && e?.detail === 1) {
        pickedAgent = { host: ws.hostID || (typeof activeHostID === 'function' ? activeHostID() : ''), ws: ws.id, id: item.terminalId };
        render();
        return;
      }
      pickedAgent = null;
      openAgentRow(ws, item);
    },
    oncontextmenu: (e) => {
      if (!e.target?.closest?.('.subagent-row')) return;
      e.preventDefault();
      agentMenu(e.clientX, e.clientY, ws, item, ownerTitle);
    },
  }, ...children), ws.id, item.terminalId, item.run, item.context, key);
  node._sidebarKey = key;
  return node;
}
// ST-03: what the Agent's tab menu offers, from its sidebar row, rename
// included (FT130-01 supersedes U137's tab-only rename).
function agentMenu(x, y, ws, item, title) {
  const hostID = ws.hostID || activeHostID();
  const hostByWs = agentsByWsFor(hostID);
  const card = item.managed ? (hostByWs ? liveCard(item.run, hostByWs) : null) || item.agent : null;
  const plan = planOf({ plan: card?.plan });
  const there = async (fn) => {
    if (!isFocusedWs(ws)) {
      try { await hooks.pick(ws.id, item.context || null, hostID); }
      catch (e) { toastError('打开工作区失败：', e); return; }
      if (!isFocusedWs(ws)) return;
    }
    fn();
  };
  contextMenu(x, y, [
    { header: title },
    { label: '打开', icon: 'terminal', onClick: () => openAgentRow(ws, item) },
    card && earlyEnd(card) ? { label: RETRY_FORK, icon: 'branch', onClick: () => bus.emit('fork-retry', { card }) } : null,
    card ? { label: '查看会话信息', icon: 'agents', onClick: () => there(() => bus.emit('open-agent', item.run)) } : null,
    card ? { label: '重置状态', icon: 'refresh', title: '把这个 Agent 显示为已完成，忽略之前的问题和卡住的运行状态', onClick: () => bus.emit('agent-reset', { run: item.run, hostID, wsID: ws.id }) } : null,
    card ? interruptItem(card) : null,
    // A failed status hook has its own restart entry (FT68-01, below); one
    // restart per menu.
    card && !card.hookFailure ? restartItem(card) : null,
    card?.hookFailure ? { label: RESTART_LABEL, icon: 'refresh', title: HOOK_FAILURE_TEXT, onClick: () => there(() => bus.emit('agent-restart-keep', item.run)) } : null,
    ...(answerable(card) ? answerMenuItems({ run: item.run, hostID, ws: ws.id, crossWorkspace: !isFocusedWs(ws), terminal: item.terminalId, ctx: item.context }) : []),
    { label: '重命名…', icon: 'edit', onClick: () => renameAgentRow(ws, item, card, title) },
    // UN-L: the row's plan chip is not a Tab stop; this is its keyboard way in.
    plan ? { label: `查看计划（${chipText(plan)}）`, icon: 'task', onClick: () => openPlan(['row:' + item.run], () => (hostByWs ? liveCard(item.run, hostByWs) : null)?.plan || card?.plan, { fallbackAnchor: () => document.querySelector(`.ws-card[data-ws-card-host="${CSS.escape(hostID)}"] .t-row[data-ws="${CSS.escape(ws.id)}"][data-id="${CSS.escape('agent:' + item.terminalId)}"]`) || document.querySelector(`.t-row[data-ws="${CSS.escape(ws.id)}"][data-id="${CSS.escape('agent:' + item.terminalId)}"]`) }) } : null,
    { label: '复制标题', icon: 'copy', onClick: () => copy(title, '已复制标题') },
    ...(item.managed ? ['-', ...agentNotifyItems(item.run, ws.id, { hostID, card })] : []),
    ...(item.managed ? ['-', ...agentBudgetItems(item.run, { x, y, hostID, ws: ws.id, card })] : []),
    ...(item.run ? ext.agentMenu.flatMap((fn) => fn(ws, item, title) || []) : []),
    '-',
    { label: '关闭终端', icon: 'x', danger: true, onClick: () => closeAgentTerminal(ws, item, title) },
  ].filter(Boolean), { label: `${title} 菜单` });
}
// A managed Agent is renamed (PUT /api/agents/{run}), like its tab; a
// hand-started CLI row shows its terminal's title, so that is what changes.
async function renameAgentRow(ws, item, card, title) {
  const hostID = ws?.hostID || activeHostID(), hostApi = apiFor(hostID);
  if (card) { if (await renameAgentDialog(card)) render(); return; }
  const next = await promptDialog('重命名', { value: title, label: '标题（留空恢复自动标题）' });
  if (next == null) return;
  try {
    const info = await hostApi.renameTerminal(item.terminalId, next);
    applyTerminalTitle(hostID, item.terminalId, info.title, info.pinned === true);
    toast('已重命名');
  } catch (e) { toastError('重命名失败：', e); }
}
// A terminal this page has open closes through the tab's path (confirm,
// 最近关闭 record). One in another workspace has no pane here: confirm and
// close it on the server.
export async function closeAgentTerminal(ws, item, title) {
  const hostID = ws.hostID || activeHostID();
  const hostApi = apiFor(hostID);
  // A same-id workspace on another host is not this page's pane.
  if (sameHostID(hostID, activeHostID()) && ws.id === app.wsId && closeTerminal(item.terminalId)) return;
  const intent = beginNavigation();
  const origin = focusRef();
  const card = item.agent;
  const bg = card?.state === 'done' ? { count: card.backgroundCommands || 0, names: card.backgroundNames || [] } : null;
  const note = item.managed ? await queueNoteOf([item.run], hostID) : '';
  if (!intent() || !stillFocused(origin)) return;
  const { title: q, body, ok } = closePaneText(title, item.managed, bg, note);
  if (!(await confirmDialog(q, body, { ok, danger: true, navigationIntent: intent }))) return;
  try { await hostApi.deleteTerminal(item.terminalId); }
  catch (e) { if (e.status !== 404) { if (hostFocused(origin.hostID)) toastError('关闭失败：', e); return; } }
  if (hostFocused(hostID)) {
    refreshAgentTerminals();
    bus.emit('agents-changed');
  } else {
    bus.emit('remote-terminal-closed', { hostID, wsID: ws.id, terminalId: item.terminalId, run: item.run || '' });
  }
}
async function openAgentRow(ws, item) {
  const seq = ++navSeq;
  if (typeof beginNavigation === 'function') beginNavigation();
  landing = { hostID: ws.hostID || activeHostID(), ws: ws.id, id: item.terminalId, seq };
  let landed = false;
  const existingPane = typeof paneOf === 'function' ? paneOf(item.terminalId, ws.hostID) : null;
  const wantLatest = !!(item.unread || existingPane?.unread?.() || existingPane?.chat?.tailEnd !== undefined);
  try {
    const local = sameHostID(ws.hostID || activeHostID(), activeHostID());
    const nav = hooks.pick(ws.id, item.context || null, ws.hostID);
    const intent = typeof navigationIntent === 'function' ? navigationIntent() : () => true;
    // N4: a revisited workspace is drawn with its live panes before the list
    // read ends; the Agent's terminal takes the keyboard now.
    const early = seq === navSeq && isFocusedWs(ws) && workspaceSettling() && focusTerminal(item.terminalId, { intent, revealLatest: wantLatest });
    const ui = local ? app.ui : null, ctx = app.ui.ctx;
    let ok;
    try { ok = await nav; }
    catch (e) { toastError('打开 Agent 失败：', e); return; }
    if (ok === false || !intent() || seq !== navSeq || !isFocusedWs(ws) || (ui && (app.ui !== ui || app.ui.ctx !== ctx))) return;
    // The existing terminal is the destination; never open a new session page.
    landed = early ? !!paneOf(item.terminalId) : await openTerminal(item.terminalId, { hostID: ws.hostID, ws: ws.id, intent, valid: () => seq === navSeq && intent(), revealLatest: wantLatest });
  } finally {
    // Not landed (failed, gone, or overtaken): the tree stops showing this
    // Agent as the destination.
    if (!landed && landing?.seq === seq) { landing = null; renderSoon(); }
  }
}
// N5: what hovering row `r` would prefetch, or null (this workspace, other rows).
function prefetchTarget(r) {
  if (r?.dataset.host && r.dataset.host !== activeHostID()) return null;
  const ws = r?.dataset.ws, id = r?.dataset.id || '';
  if (!ws || ws === app.wsId) return null;
  if (id.startsWith('agent:')) return { key: id, ws, terminal: id.slice('agent:'.length) };
  if (id.startsWith('ws:')) return { key: id, ws };
  return null;
}
function toggleWorkspace(id, hostID = activeHostID()) {
  if (renaming?.composing || renaming?.cancelOnBlur) renaming = null;
  const set = collapsedWorkspaces(hostID);
  if (set.has(id)) set.delete(id); else set.add(id);
  saveCollapsedWorkspaces(hostID); render();
}

// `sig` is what the row's handlers captured that the DOM does not show (patchChildren keeps the row only if it matches).
// A-06: a row's inline buttons are not Tab stops (one stop per tree, ARIA
// tree pattern); each one is also in the row's menu (ContextMenu / ⇧F10).
const MENU_KEY = isMac ? '⇧F10' : 'Shift+F10';
function row({ sig, id, ctx, ws, host, lvl, kind, cls, selected, expanded, label, kids, onClick, onToggle, menu, noMore, actions, title }) {
  const more = !actions && menu && !noMore ? h('div.row-actions',
    h('button.icon-btn.row-more', { type: 'button', tabindex: '-1', title: `更多操作 (${MENU_KEY})`, 'aria-label': `${label}：更多操作`, 'aria-haspopup': 'menu',
      onclick: (e) => { e.stopPropagation(); const b = e.currentTarget.getBoundingClientRect(); menu(b.left, b.bottom); } }, icon('more'))) : null;
  const r = h('div.t-row', {
    role: 'treeitem', tabindex: '-1', 'aria-level': String(lvl + 1), 'aria-selected': selected ? 'true' : 'false', 'aria-label': label, title,
    'aria-expanded': expanded === undefined ? undefined : String(!!expanded), dataset: { id, ...(ctx ? { ctx } : {}), ...(ws ? { ws } : {}), ...(host ? { host } : {}), ...(kind ? { kind } : {}) }, style: { '--lvl': lvl },
    onclick: (e) => { if (e.target.closest('.row-actions, button, input')) return; navSeq++; if (e.target.closest('.tw')) { (onToggle || onClick)?.(); return; } onClick?.(e); },
    oncontextmenu: menu ? (e) => { e.preventDefault(); menu(e.clientX, e.clientY); } : undefined,
  },
    h('span.tw', { 'aria-hidden': 'true' }, expanded === undefined ? null : icon('chevron')), ...kids, actions || more);
  if (cls) r.classList.add(...cls.split(/[\s.]+/).filter(Boolean));
  r._toggle = onToggle || (expanded !== undefined ? onClick : null);
  r._menu = menu;
  return sig === undefined ? r : stamp(r, sig);
}

function keyContextMenu(e, anchor, open) {
  if (!open || !(e.key === 'ContextMenu' || (e.key === 'F10' && e.shiftKey))) return false;
  e.preventDefault();
  const b = anchor.getBoundingClientRect(); open(b.left + 24, b.bottom);
  return true;
}

function onTreeKey(e) {
  const entry = e.target.closest('.agent-team-entry');
  if (entry && (e.key === 'ArrowLeft' || e.key === 'Escape')) {
    e.preventDefault(); entry.closest('.t-row').focus(); return;
  }
  if (e.target.closest('button, input, a')) return; // inline actions keep their own keyboard behavior
  const rs = rows();
  const r = e.target.closest('.t-row');
  if (!r) return;
  const i = rs.indexOf(r);
  const lvl = +r.getAttribute('aria-level');
  const exp = r.getAttribute('aria-expanded');
  const go = (x) => { if (x) { e.preventDefault(); x.focus(); } };
  switch (e.key) {
    case 'ArrowDown': go(rs[i + 1]); break;
    case 'ArrowUp': if (i === 0) { e.preventDefault(); searchEl.focus(); } else go(rs[i - 1]); break;
    case 'Home': go(rs[0]); break;
    case 'End': go(rs[rs.length - 1]); break;
    case 'ArrowRight':
      e.preventDefault();
      if (exp === 'false') { focusKey = rowFocusKey(r); r._toggle?.(); } else if (exp === 'true') go(rs[i + 1]);
      else go(r.querySelector('.agent-team-entry'));
      break;
    case 'ArrowLeft': {
      e.preventDefault();
      if (exp === 'true') { focusKey = rowFocusKey(r); r._toggle?.(); break; }
      for (let j = i - 1; j >= 0; j--) if (+rs[j].getAttribute('aria-level') < lvl) { rs[j].focus(); break; }
      break;
    }
    case 'Enter': case ' ': e.preventDefault(); focusKey = rowFocusKey(r); r.click(); break;
    case 'Escape': if (typeof statusFilter !== 'undefined' && statusFilter !== 'all') { e.preventDefault(); statusFilter = 'all'; render(); } break;
    case 'ContextMenu': case 'F10':
      keyContextMenu(e, r, r._menu);
      break;
  }
}

function ctxMenu(x, y, ws, it) {
  const cur = ws.id === app.wsId;
  const trunk = it.kind === 'main' || it.kind === 'repo';
  const pinned = cur && app.ui.selected.includes(it.path);
  // 「在 Mac 上打开」 this repository/directory in a Mac app.
  const external = openInAppItems({ hostID: activeHostID(), paths: [it.path], isDir: true });
  contextMenu(x, y, [
    { header: it.name },
    { label: '新建终端', icon: 'terminal', onClick: () => hooks.newTerminal(ws.id, it.key) },
    { label: '新建 Agent…', icon: 'agents', onClick: () => hooks.newAgent(ws.id, it.key) },
    { label: '浏览工作区文件', icon: 'files', onClick: () => hooks.openFiles(ws.id, it.key) },
    ...(external.length ? ['-', ...external] : []),
    '-',
    { label: it.roots.length > 1 ? '复制路径（全部仓库）' : '复制路径', icon: 'copy', onClick: () => copy(it.path || it.roots.join('\n')) },
    trunk && cur ? { label: pinned ? '移出已选仓库' : '加入已选仓库（排在前面）', icon: 'pin', onClick: () => {
      const s = new Set(app.ui.selected);
      if (pinned) s.delete(it.path); else s.add(it.path);
      app.ui.selected = [...s]; saveUiNow(); render();
    } } : null,
    ...taskMenuItems(ws, it),
    ...setupMenuItems(ws, it),
    ...ext.menu.flatMap((fn) => fn(ws, it) || []),
  ].filter(Boolean), { label: `${it.name} 菜单` });
}
async function copy(text, done = '已复制路径') {
  try {
    await (typeof writeClipboard === 'function' ? writeClipboard(text) : navigator.clipboard.writeText(text));
    toast(done);
  } catch { toast('复制失败：浏览器不允许访问剪贴板', 'warn'); }
}
function projectMenu(x, y, p) {
  const members = app.workspaces.filter((w) => w.projectId === p.id).length;
  const empty = !members;
  const pins = typeof projectPinItems === 'function' ? projectPinItems(p) : [];
  contextMenu(x, y, [
    { header: p.name },
    { label: '新建工作区…', icon: 'plus', onClick: () => newWorkspace(p.id) },
    { label: '项目目录…', icon: 'folder', onClick: () => projectDirectories(p) },
    { label: '编辑项目…', icon: 'edit', onClick: () => editProject(p) },
    { label: collapsedProjects().has(p.id) ? '展开项目' : '折叠项目', icon: 'chevron', onClick: () => toggleProject(p.id) },
    { label: '复制默认路径', icon: 'copy', onClick: () => copy(p.path) },
    ...(pins.length ? ['-', ...pins] : []),
    '-',
    // ST-18: a disabled entry says why.
    { label: '删除空项目…', icon: 'trash', danger: true, disabled: !empty, title: empty ? undefined : `先删除项目里的 ${members} 个工作区`, sub: empty ? undefined : `${members} 个工作区`, onClick: async () => {
      if (!(await confirmDialog(`删除项目「${p.name}」？`, '只删除空项目记录，目录保留。', { ok: '删除', danger: true }))) return;
      const hostID = activeHostID();
      try {
        await apiFor(hostID).deleteProject(p.id);
        if (!hostFocused(hostID)) return; // deleted there; this page shows another host now
        app.projects = app.projects.filter((x) => x.id !== p.id);
        repoHints.bound(hostID).delete(p.id);
        collapsedProjects().delete(p.id); saveCollapsed();
        hooks.workspacesChanged(null);
      } catch (e) { toastError('删除项目失败：', e); }
    } },
  ], { label: `${p.name} 项目菜单` });
}
// Resolve the target workspace first. A subsequent navigation supersedes
// the request, including when a different host is still connecting.
async function composeIn(ws, hostID = ws.hostID) {
  const intent = beginNavigation();
  try {
    if (!isFocusedWs(ws) || hostID && !hostFocused(hostID)) await hooks.pick(ws.id, null, hostID, { intent });
    if (intent() && isFocusedWs(ws) && (!hostID || hostFocused(hostID))) bus.emit('run', 'newSession');
  } catch (e) {
    if (intent()) toastError('打开工作区失败：', e);
  }
}
function wsMenu(x, y, w) {
  const focus = focusPaths(w);
  const tasks = workspaceTaskItems(w).filter(Boolean);
  // The workspace's focused repositories (else all of them) as Mac-app targets;
  // dependencies often span several repositories, which VS Code opens as one
  // multi-root window and Zed opens one project of.
  const external = openInAppItems({ hostID: activeHostID(), isDir: true,
    paths: focus.length ? focus : (w.roots || []).map((r) => r.path).filter(Boolean) });
  contextMenu(x, y, [
    { header: w.name },
    // ST-18 groups: repositories and directories / sessions / checkpoints /
    // tasks / edit / notify level / delete.
    { label: focus.length ? '管理关注仓库…' : '添加仓库…', icon: 'folderOpen', onClick: () => openFocusPicker(w) },
    { label: '选择工作目录…', icon: 'folder', onClick: () => openDirectories(w) },
    ...(external.length ? ['-', ...external, '-'] : ['-']),
    { label: '新会话', key: isFocusedWs(w) ? shortcutOf('newSession') : '', onClick: () => composeIn(w) },
    withNew('cmd:activeSessions', { label: '活动会话…', icon: 'agents', onClick: () => openActivities(w) }),
    '-',
    { label: '创建检查点', icon: 'restore', onClick: () => import('./checkpoints.js').then((m) => m.createManualCheckpoint(w)).catch((e) => toastError('创建检查点失败：', e)) },
    { label: '检查点…', icon: 'diff', onClick: () => import('./checkpoints.js').then((m) => m.openCheckpoints(w)).catch((e) => toastError('打开检查点失败：', e)) },
    ...(tasks.length ? ['-', ...tasks] : []),
    '-',
    { label: '工作区详情…', icon: 'file', onClick: () => openWorkspaceDetails(w, { x, y }) },
    ...workspaceStatusItems(w),
    ...workspaceLineageItems(w),
    '-',
    { label: '重命名工作区…', icon: 'edit', onClick: () => renameWorkspace(w) },
    { label: '复制路径', icon: 'copy', onClick: () => copy(w.roots.filter((r) => !r.linked && !r.external).map((r) => r.path).join('\n')) },
    '-',
    ...workspaceNotifyItems(w),
    '-',
    { label: '删除工作区…', icon: 'trash', danger: true, onClick: () => deleteWorkspace(w) },
    '-',
    ...workspacePinItems(w),
  ].filter(Boolean), { label: `${w.name} 工作区菜单` });
}

// FT15-01: the confirmation lists what deleting ends and what moves to the
// backup (the server's plan). A plan that changed meanwhile (409 with a
// fresh plan) is shown again instead of deleting something unconfirmed.
async function deleteWorkspace(w) {
  const hostID = w.hostID || activeHostID(), hostApi = apiFor(hostID), intent = navigationIntent();
  let plan;
  try { plan = await hostApi.deletePlan(w.id); }
  catch (e) { toastError('读取工作区内容失败：', e); return; }
  for (;;) {
    // A plan read that finishes after navigation must not open its old confirmation
    // over newer UI. An accepted delete still completes on its host.
    if (!hostFocused(hostID) || !intent()) return;
    const { title, body, ok } = deleteText(w.name, plan);
    // Bind this operation's intent so the real confirm click/keypress does not
    // begin a newer navigation: a 409 must loop back and re-show the fresh plan.
    if (!(await confirmDialog(title, body, { ok, danger: true, navigationIntent: intent }))) return;
    let res;
    try { res = await hostApi.deleteWorkspace(w.id, { plan: plan.token, close: plan.terminals.length > 0 }); }
    catch (e) {
      if (e instanceof ApiError && e.status === 409 && e.body?.plan) { plan = e.body.plan; continue; }
      toastError('删除失败：', e);
      return;
    }
    if (plan.terminals.length) recordClosedTerminals(w.id, closedRecords(plan), hostID);
    bus.emit('workspace-deleted', { hostID, wsID: w.id });
    if (hostFocused(hostID)) {
      const detached = app.workspaces.filter((x) => x.parentId === w.id).map((x) => ({ ...x, parentId: '' }));
      app.workspaces = app.workspaces.filter((x) => x.id !== w.id).map((x) => x.parentId === w.id ? { ...x, parentId: '' } : x);
      // Keep the layout history: terminal IDs and contexts still belong to
      // this workspace even after its navigation record is removed.
      hooks.workspacesChanged(null, w.id);
      for (const child of detached) bus.emit('workspace-updated', { ws: child });
    } else {
      const cat = catalogOf(hostID);
      if (cat) noteCatalog(hostID, cat.projects, cat.workspaces.filter((x) => x.id !== w.id).map((x) => x.parentId === w.id ? { ...x, parentId: '' } : x));
    }
    for (const n of deleteNotices(w.name, res)) toast(n.text, n.kind);
    return;
  }
}

// 恢复已删除的工作区 (FT15-01): the backups, newest first.
export async function openDeletedWorkspaces() {
  const hostID = activeHostID(), hostApi = apiFor(hostID), intent = navigationIntent();
  let list;
  try { list = (await hostApi.deletedWorkspaces()).filter((b) => !b.restored); }
  catch (e) { toastError('读取已删除的工作区失败：', e); return false; }
  // A list read that finishes after navigation must not open its old modal.
  if (!hostFocused(hostID) || !intent()) return false;
  if (!list.length) { toast('没有可恢复的工作区'); return false; }
  let ctl = null;
  const rows = h('div.session-list', { role: 'list', 'aria-label': '已删除的工作区' });
  for (const b of list) {
    const { title, detail, restorable } = deletedRow(b);
    const main = h('span.session-main', h('span.nm', title), h('span.sub', detail));
    // BG175-01: an unreadable backup is never purged; it is shown with
    // why and where, for the user to deal with. Copying its path is all
    // the row does.
    if (!restorable) {
      rows.append(h('button.list-row.session-row', {
        type: 'button', role: 'listitem', 'aria-label': `${title}，${detail}，复制路径`,
        title: '复制备份目录路径', onclick: () => copy(b.path),
      }, main));
      continue;
    }
    rows.append(h('button.list-row.session-row', {
      type: 'button', role: 'listitem', 'aria-label': `${title}，${detail}，删除于 ${whenText(b.deletedAt)}`,
      onclick: async () => {
        // The restore belongs to this click and the list's source host. Once
        // submitted it completes there, but only its living intent may navigate.
        const intent = navigationIntent();
        ctl?.close(null);
        try {
          const { workspace, warnings } = await hostApi.restoreWorkspace(b.name);
          const ws = { ...workspace, hostID };
          if (hostFocused(hostID)) {
            app.workspaces.push(ws); hooks.workspacesChanged(ws);
          } else {
            const cat = catalogOf(hostID);
            if (cat) noteCatalog(hostID, cat.projects, [...cat.workspaces, ws]);
          }
          if (intent()) {
            if (hostFocused(hostID)) revealWorkspace(ws.id);
            hooks.pick(ws.id, null, hostID, { intent });
            toast(`已恢复「${ws.name}」`);
          } else {
            toast(`已恢复「${ws.name}」`, '', { action: { label: '打开', run: () => hooks.pick(ws.id, null, hostID) } });
          }
          for (const msg of warnings || []) toast(msg, 'err');
        } catch (e) { toastError('恢复失败：', e); }
      },
    }, main, timeTag(b.deletedAt, { cls: '.session-time' })));
  }
  modal({ title: '恢复已删除的工作区', body: rows, buttons: [{ label: '关闭', value: null }], init: (c) => { ctl = c; } });
  return true;
}

// A small on-demand activity view keeps background-session attachment and
// delivery badges reachable without repeating the complete Agent list.
export async function openActivities(ws) {
  if (!ws) return;
  if (app.wsId !== ws.id) {
    try { await hooks.pick(ws.id, null); }
    catch (e) { toastError('打开会话失败：', e); return; }
  }
  if (!isFocusedWs(ws)) return;
  let ctl;
  const controls = h('div'), list = h('div');
  const paint = () => {
    if (deferRender(paint)) return;
    const active = document.activeElement;
    const row = list.contains(active) ? active.closest('[data-run]') : null;
    const focus = row && { run: row.dataset.run, index: [...row.querySelectorAll('button, a, [role="button"]')].indexOf(active) };
    const backgroundCtl = backgroundControls();
    if (backgroundCtl && backgroundCtl.parentElement !== controls) controls.replaceChildren(backgroundCtl);
    if (!backgroundCtl) controls.replaceChildren();
    list.replaceChildren();
    const items = allContexts(currentTree(ws, { includeRetired: true, focus: false }), { earlier: true }).flatMap((it) => (it.agents || []).map((a) => ({ a, ctx: it.key })));
    const unique = [...new Map(items.map((it) => [it.a.run, it])).values()];
    const managed = unique.filter(({ a }) => !a.background).sort((x, y) => attention(y.a) - attention(x.a)).slice(0, 3);
    for (const { a, ctx } of managed) {
      const extra = agentExtras.map((fn) => fn(a)).filter(Boolean);
      for (const { node } of extra) if (node.matches('button, a, [role="button"]')) node.tabIndex = 0;
      const baseStatus = typeof agentDisplayStatus === 'function' ? agentDisplayStatus(a) : uiStatus(a);
      const bgCount = a.backgroundCommands || 0;
      const activityStatus = (baseStatus === 'done' || baseStatus === 'interrupted') && bgCount > 0
        ? 'background'
        : baseStatus === 'waiting' || (typeof asking === 'function' && asking(a))
          ? 'waiting'
          : baseStatus === 'done' && a.unread === true ? 'unread-done' : baseStatus;
      list.append(h('div.directory-entry.activity-entry', { dataset: { run: a.run } }, h('button.directory-option', { type: 'button',
        'aria-label': `${a.title || a.profile}，${typeof agentDisplayText === 'function' ? agentDisplayText(a) : stateLabel(a)}${extra.map((x) => '，' + x.label).join('')}`,
        onclick: async () => {
          ctl.close(null);
          if (typeof beginNavigation === 'function') beginNavigation();
          const seq = ++navSeq;
          const targetWs = a.ws || ws.id;
          const nav = hooks.pick(targetWs, ctx);
          const intent = typeof navigationIntent === 'function' ? navigationIntent() : () => true;
          let ok;
          try { ok = await nav; }
          catch (e) { toastError('打开会话失败：', e); return; }
          if (ok === false || !intent() || seq !== navSeq || !hostFocused(ws.hostID || activeHostID()) || app.wsId !== targetWs || app.ui.ctx !== ctx) return;
          await openTerminal(a.terminal, { hostID: ws.hostID, ws: targetWs, intent, valid: () => seq === navSeq && intent() });
        } }, icon('agents'), h('span.directory-label', a.title || a.profile), statusEl(activityStatus, { sm: true })), ...extra.map((x) => x.node)));
    }
    for (const { a } of unique.filter(({ a }) => a.background)) {
      const entry = backgroundRow(a, 0);
      entry.dataset.run = a.run;
      entry.setAttribute('role', 'group');
      entry.removeAttribute('aria-level'); entry.removeAttribute('aria-selected');
      list.append(entry);
    }
    if (!unique.length) list.append(h('div.none', '当前没有活动会话'));
    if (focus) [...list.children].find(e => e.dataset.run === focus.run)?.querySelectorAll('button, a, [role="button"]')[focus.index]?.focus({ preventScroll: true });
  };
  const body = h('div', controls, list, h('button.btn.sm', { type: 'button', onclick: () => { ctl.close(null); bus.emit('run', 'overview'); } }, '查看所有 Agent'));
  paint();
  const offAgents = bus.on('agents', paint);
  const offExtras = bus.on('agent-extras', paint);
  const offWorkspace = bus.on('workspace', () => ctl?.close(null));
  try {
    await modal({ title: `活动会话 · ${ws.name}`, body, buttons: [{ label: '关闭', value: null }], init: (c) => { ctl = c; } });
  } finally { offAgents(); offExtras(); offWorkspace(); }
}

// Root/task operations are deliberately on demand, with the original context
// keys and extension menus (Git review, task operations, MR links, etc.).
// retired: start with 「显示已退役任务」 on (FT144-01: a task retired with its
// Agents still running).
export async function openDirectories(ws, { retired = false } = {}) {
  if (!ws) return;
  let ctl;
  const focus = focusPaths(ws);
  const emptyFocus = focus.length === 0;
  const list = h('div.directory-list', { role: 'group', 'aria-label': '工作目录' });
  const history = h('input', { type: 'checkbox', 'aria-label': '显示已退役任务', checked: retired || undefined, onchange: () => paint() });
  const input = h('input.text', { type: 'search', 'aria-label': '筛选工作目录', placeholder: '筛选目录、任务或分支', oninput: () => paint() });
  // A single-repository task is one row (W-04, like ⌘K); it opens whichever
  // of its two contexts was used last. FT58-03: a directory picked here is
  // where the user goes to type: the keyboard goes to its terminal, not back
  // to the button that opened this.
  const choose = (it) => { navSeq++; ctl.close(null, { restoreFocus: false }); hooks.pick(ws.id, switcherKey(it, ws.id, store.get(activeSlot(CTX_MRU_KEY), [])), { focus: true }); };
  let earlierOpen = false; // D65: idle tasks start folded in 「更早」
  let doneOpen = false; // FT39-03: finished tasks start folded too
  const head = h('div.directory-focus-head',
    h('button.btn.sm', { type: 'button', onclick: () => { ctl.close(null); openFocusPicker(ws); } }, icon('folderOpen'), emptyFocus ? '添加仓库…' : '管理关注仓库…'),
    h('span.hint', focus.length ? `已关注 ${focus.length} 个项目目录` : '尚未添加仓库'));
  const focusProjectRoot = async (root) => {
    try {
      const updated = await updateWorkspaceFocus(ws, [...new Set([...focusPaths(ws), root.path])]);
      navSeq++; ctl.close(null, { restoreFocus: false });
      hooks.pick(updated.id, rootKey(root.path), { focus: true });
    } catch (e) { toastError('选择关注仓库失败：', e); }
  };
  const paint = () => {
    if (deferRender(paint)) return;
    // A workspace event rebuilds the list; keep the keyboard on the same
    // directory by its data-ctx/data-root instead of the replaced node.
    const active = document.activeElement;
    const focusOption = active && list.contains(active) ? active.closest('.directory-option') : null;
    const focusKey = focusOption ? focusOption.dataset.ctx || focusOption.dataset.root || null : null;
    const refocus = () => {
      if (!focusKey) return;
      const again = [...list.querySelectorAll('.directory-option')].find((e) => (e.dataset.ctx || e.dataset.root) === focusKey);
      again?.focus({ preventScroll: true });
    };
    list.textContent = '';
    if (emptyFocus) {
      list.append(h('div.focus-empty',
        h('p', '这个工作区还没有关注仓库。'),
        h('p.hint', '选择这个工作区使用的仓库；已有终端和编辑器不受影响。')));
      // Saved directories only: linked worktrees come with their repository.
      for (const root of ws.roots.filter((r) => !r.linked && !r.external)) {
        const kind = root.kind === 'worktree' ? 'task' : root.kind === 'folder' ? 'folder' : 'repo';
        list.append(h('div.directory-entry',
          h('button.directory-option', { type: 'button', dataset: { root: root.path }, title: root.path,
            'aria-label': `关注项目目录 ${root.name}`,
            onclick: () => focusProjectRoot(root) },
          icon(kind), h('span.directory-label', h('span', root.name), h('small', root.path))),
          h('button.btn.sm', { type: 'button', onclick: () => focusProjectRoot(root) }, '关注并打开')));
      }
      if (!ws.roots.length) list.append(h('div.none', '项目还没有目录，请先在项目菜单中添加。'));
      refocus();
      return;
    }
    const q = input.value.trim();
    const tree = currentTree(ws, { includeRetired: history.checked });
    // A query searches 「更早」 too; without one it stays folded below.
    // FT39-03: a finished task (an extension says so: every MR merged) with no
    // Agent and no terminal folds into 「已全部合入」; a query still finds it.
    const terms = contextsWithTerminals();
    const quiet = (t) => !t.retired && [t, ...t.children].every((x) => !x.agents?.length && !terms.has(x.key));
    const done = q ? [] : tree.tasks.filter((t) => quiet(t) && ext.done.some((fn) => fn(ws, t)));
    const doneKeys = new Set(done.flatMap((t) => [t.key, ...t.children.map((c) => c.key)]));
    // W-04: a single-repository task is one row (switcherContexts).
    const matches = searchContexts(switcherContexts(tree, { earlier: !!q }), q).filter(({ it }) => !doneKeys.has(it.key));
    const entry = (it) => {
      const badges = ext.badge.map((fn) => fn(ws, it)).filter(Boolean);
      const title = [it.requirement ? '需求：' + requirementLine(it.requirement, 120) : '', it.path || it.roots.join('\n'), it.branch].filter(Boolean).join('\n');
      list.append(h('div.directory-entry',
        h('button.directory-option', { type: 'button', dataset: { ctx: it.key, ws: ws.id }, title,
          'aria-label': [it.name, it.retired ? '已退役' : '', it.branch, ...badges.map((b) => b.label)].filter(Boolean).join('，'),
          'aria-pressed': String(ws.id === app.wsId && (it.keys || [it.key]).includes(app.ui.ctx)), onclick: () => choose(it),
          onkeydown: (e) => keyContextMenu(e, e.currentTarget, (x, y) => ctxMenu(x, y, ws, it)),
          oncontextmenu: (e) => { e.preventDefault(); ctxMenu(e.clientX, e.clientY, ws, it); } },
        icon(it.kind === 'task' ? 'task' : 'folder'), h('span.directory-label', h('span', it.name), h('small', contextDetail(it))), ...badges.map((b) => b.el)),
        h('button.icon-btn', { type: 'button', title: '目录操作', 'aria-label': `${it.name}：目录操作`, 'aria-haspopup': 'menu', onclick: (e) => { const b = e.currentTarget.getBoundingClientRect(); ctxMenu(b.left, b.bottom, ws, it); } }, icon('more'))));
    };
    for (const { it } of matches) entry(it);
    if (done.length) {
      list.append(h('button.directory-earlier.directory-done', { type: 'button', 'aria-expanded': String(doneOpen),
        title: '每个仓库的 MR 都已合入、没有 Agent 和终端的任务；不会自动退役',
        onclick: () => { doneOpen = !doneOpen; paint(); } }, icon(doneOpen ? 'chevronDown' : 'chevron'), `已全部合入（${done.length}）`));
      if (doneOpen) {
        for (const it of switcherContexts({ main: [], more: [], tasks: done })) entry(it);
        list.append(h('div.directory-done-act', h('button.btn.sm', { type: 'button', onclick: () => retireTasksDialog(ws, done.map((t) => t.name)) }, `退役这些任务…`)));
      }
    }
    if (!q && tree.earlier.length) {
      list.append(h('button.directory-earlier', { type: 'button', 'aria-expanded': String(earlierOpen),
        title: '14 天没有提交或检出，或分支已合入且一天没动的任务；有 Agent 或终端的不在这里',
        onclick: () => { earlierOpen = !earlierOpen; paint(); } }, icon(earlierOpen ? 'chevronDown' : 'chevron'), `更早（${tree.earlier.length}）`));
      if (earlierOpen) for (const it of switcherContexts({ main: [], more: [], tasks: tree.earlier })) entry(it);
    }
    if (!matches.length && !done.length && !(!q && tree.earlier.length)) list.append(h('div.none', '关注仓库里没有匹配的目录，可用上方「管理关注仓库…」调整。'));
    refocus();
  };
  // A picker: 「显示已退役任务」 and the filter only steer the list, so closing
  // it never asks 「放弃已填的内容？」 (FT54-01).
  const dirIme = typeof createImeGuard === 'function' ? createImeGuard() : null;
  const unbindDirIme = dirIme && typeof bindImeGuard === 'function' ? bindImeGuard(input, dirIme) : () => {};
  const body = h('div', { dataset: { draft: 'off' } }, head, ...(emptyFocus ? [] : [h('label.directory-retired', history, ' 显示已退役任务'), input]), list);
  body.addEventListener('keydown', (e) => {
    if (dirIme?.ownsKeyDown(e)) return;
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      const opts = $$('.directory-option', list), i = opts.indexOf(document.activeElement);
      const next = e.key === 'ArrowDown' ? opts[Math.min(i + 1, opts.length - 1)] : i <= 0 ? (emptyFocus ? null : input) : opts[i - 1];
      if (next) { e.preventDefault(); next.focus(); }
    } else if (e.key === 'Enter' && e.target === input && !e.isComposing) { e.preventDefault(); list.querySelector('.directory-option')?.click(); }
  });
  paint();
  // A task retired or extended from this dialog's own menu changes the workspace
  // under it: the list follows, it does not keep the task as it was.
  const offUpdated = bus.on('workspace-updated', () => { ws = app.workspaces.find((w) => w.id === ws.id) || ws; paint(); });
  const offNotes = bus.on('self-notes', paint); // a task note's mark (FT44-04)
  const offPrecheck = bus.on('precheck-changed', paint);
  const offWs = bus.on('workspace', () => ctl?.close(null, { restoreFocus: false }));
  try {
    await modal({ title: `选择工作目录 · ${ws.name}`, body, buttons: [{ label: '关闭', value: null }], init: (c) => { ctl = c; } });
  } finally { unbindDirIme?.(); offUpdated(); offNotes(); offPrecheck(); offWs(); }
}

// Persist one workspace's focused Project directories. Other workspaces keep
// their own selection; Project membership and sessions are untouched.
async function updateWorkspaceFocus(ws, paths) {
  const hostID = ws.hostID || activeHostID();
  const updated = await apiFor(hostID).updateWorkspace(ws.id, { focus: paths });
  if (!hostFocused(hostID)) return updated;
  const i = app.workspaces.findIndex((w) => w.id === ws.id);
  if (i >= 0) app.workspaces[i] = updated;
  bus.emit('workspace-updated', { ws: updated });
  return updated;
}

// Explicit "关注仓库" picker: only the Project's registered directory pool is
// listed; adding a folder uses the OS picker and never scans children.
export async function openFocusPicker(ws = app.ws) {
  if (!ws) return false;
  const hostID = ws.hostID || activeHostID(), hostApi = apiFor(hostID);
  const target = () => (hostFocused(hostID) && app.workspaces.find((w) => w.id === ws.id)) || ws;
  const selected = new Set(focusPaths(target()));
  const list = h('div.directory-list.focus-list', { role: 'group', 'aria-label': '项目目录' });
  const err = h('div.error-text', { role: 'alert' });
  // W-02: hundreds of directories need a filter; 「全选筛选结果」 checks what it shows.
  const filter = h('input.text', { type: 'search', 'aria-label': '筛选项目目录', placeholder: '筛选目录或路径', oninput: () => paint() });
  let saving = false, shown = [];
  const paint = () => {
    const current = target();
    list.replaceChildren();
    // Saved directories: a repository's linked worktrees come with it (D65).
    const linked = new Map();
    for (const r of current.roots) if (r.linked) linked.set(r.linked, (linked.get(r.linked) || 0) + 1);
    shown = directoryRows(current.roots.filter((r) => !r.linked && !r.external), filter.value);
    for (const root of shown) {
      const checked = selected.has(root.path);
      const n = linked.get(root.path) || 0;
      const box = h('input', { type: 'checkbox', checked: checked || undefined, 'aria-label': `关注 ${root.name}` });
      box.addEventListener('change', () => { if (box.checked) selected.add(root.path); else selected.delete(root.path); });
      list.append(h('label.directory-entry.focus-row', { dataset: { root: root.path } }, box,
        icon(root.kind === 'worktree' ? 'task' : root.kind === 'folder' ? 'folder' : 'repo'),
        h('span.directory-label', h('span', root.name), h('small', root.path)),
        h('span.kind', { title: n ? `关注后它的 ${n} 个 worktree 一起出现，按名字归成任务` : undefined },
          root.missing ? '已不存在' : root.kind === 'worktree' ? 'worktree' : root.kind === 'folder' ? '普通目录' : n ? `仓库 · ${n} 个 worktree` : '仓库')));
    }
    if (!current.roots.length) list.append(h('div.none', '项目还没有目录，请先用「添加目录…」加入。'));
    else if (!shown.length) list.append(h('div.none', '没有匹配的目录'));
    add.disabled = saving;
  };
  const add = h('button.btn', { type: 'button', onclick: async () => {
    const current = target();
    const paths = await pickFolder({ title: '添加项目目录并关注', start: current.path, multi: true, hostID });
    if (!paths?.length) return;
    saving = true; err.textContent = ''; paint();
    try {
      const { selectedRoots } = await hostApi.addProjectRoots(current.projectId, paths);
      if (hostFocused(hostID)) await refreshProjectViews();
      for (const root of selectedRoots) selected.add(root);
      paint();
    } catch (e) { showError(err, e); }
    finally { saving = false; paint(); }
  } }, icon('folderPlus'), '添加目录…');
  const clear = h('button.btn.sm', { type: 'button', onclick: () => { selected.clear(); paint(); } }, '清空');
  const all = h('button.btn.sm', { type: 'button', onclick: () => { for (const r of shown) selected.add(r.path); paint(); } }, '全选筛选结果');
  paint();
  const result = await modal({
    title: `关注仓库 · ${ws.name}`,
    body: h('div',
      h('p.hint', '选择这个工作区使用的仓库。项目和已有会话不受影响。'),
      filter, list,
      h('div.focus-actions', add, all, clear), err),
    buttons: [{ label: '取消', value: null }, { label: '保存关注', primary: true, onClick: async (ctl) => {
      const btn = ctl.box.querySelector('footer .btn.primary');
      err.textContent = ''; btn.disabled = true; saving = true;
      try { await updateWorkspaceFocus(target(), [...selected]); return true; }
      catch (e) { showError(err, e); return false; }
      finally { saving = false; paint(); btn.disabled = false; }
    } }],
  });
  return result === true;
}

// A directory removal is two requests around one explicit confirmation. A
// changed plan closes this dialog and opens the fresh server plan; an ordinary
// failure stays in place with its error and keyboard focus.
async function removeProjectDirectory(hostID, hostApi, project, path, alive = () => hostFocused(hostID)) {
  let plan;
  try { plan = await hostApi.projectRootRemovalPlan(project.id, path); }
  catch (e) { return { removed: false, error: e }; }
  for (;;) {
    if (!alive()) return { removed: false, error: null };
    const text = projectRootRemovalText(plan);
    const err = h('div.error-text', { role: 'alert' });
    const body = h('div.root-removal-plan', ...text.body.map((line) => h('p', line)), err);
    let ctlRef = null;
    const offHost = bus.on('host', () => { if (!hostFocused(hostID)) ctlRef?.close?.(null); });
    const buttons = [{ label: text.blocked ? '关闭' : '取消', value: null }];
    if (!text.blocked) buttons.push({ label: text.ok, danger: true, onClick: async (ctl) => {
      if (!hostFocused(hostID)) { ctl.close(null); return false; }
      const btn = ctl.box.querySelector('footer .btn.danger');
      btn.disabled = true; err.textContent = '';
      try {
        await whileRemovingRoots([path], () => hostApi.removeProjectRoot(project.id, path, plan.token), hostID);
        // The registration write succeeded. A view refresh failure is not a
        // reason to retry that write; the next worktrees frame also re-reads.
        if (hostFocused(hostID)) {
          try { await refreshProjectViews(); }
          catch (e) { if (hostFocused(hostID)) toastError('解除登记已保存，但刷新项目目录失败：', e); }
        }
        return true;
      } catch (e) {
        if (e instanceof ApiError && e.status === 409 && e.body?.plan) return { changed: e.body.plan };
        if (hostFocused(hostID)) showError(err, e);
        return false;
      } finally { btn.disabled = false; if (btn.isConnected) btn.focus(); }
    } });
    const result = await modal({ title: text.title, body, buttons, center: true, init: (c) => { ctlRef = c; }, onDispose: () => offHost() }).finally(() => offHost());
    if (result?.changed) { plan = result.changed; continue; }
    return { removed: result === true, error: null };
  }
}

export async function projectDirectories(project) {
  if (!project) return;
  const hostID = project.hostID || activeHostID(), hostApi = apiFor(hostID);
  const list = h('div.directory-list'), err = h('div.error-text', { role: 'alert' });
  const filter = h('input.text', { type: 'search', 'aria-label': '筛选项目目录', placeholder: '筛选目录或路径', oninput: () => paint() });
  let saving = false;
  const current = () => hostFocused(hostID) ? app.projects.find(p => p.id === project.id) : project;
  const paint = () => {
    const p = current();
    list.replaceChildren();
    // Project roots carry no view fields; a workspace of the project says which are gone.
    const roots = hostFocused(hostID) && app.workspaces.find((w) => w.projectId === p?.id)?.roots;
    const missing = new Set((roots || []).filter((r) => r.missing).map((r) => r.path));
    for (const root of directoryRows((p?.roots || []).map((r) => ({ ...r, missing: missing.has(r.path) })), filter.value)) {
      const isDefault = root.path === p.path;
      list.append(h('div.directory-entry.project-directory', { dataset: { root: root.path } },
        h('span.directory-label', h('span', root.path), h('small', [isDefault ? '默认目录' : '项目共享目录', root.missing ? '已不存在' : ''].filter(Boolean).join(' · '))),
        h('button.btn.sm', { type: 'button', disabled: isDefault || saving, 'aria-label': `设为默认目录 ${root.path}`, onclick: async () => {
          saving = true; err.textContent = ''; paint();
          try { await hostApi.updateProject(p.id, { path: root.path }); if (hostFocused(hostID)) await refreshProjectViews(); }
          catch (e) { showError(err, e); }
          finally { saving = false; paint(); }
        } }, isDefault ? '当前默认' : '设为默认'),
        h('button.btn.sm', { type: 'button', disabled: saving, 'aria-label': `解除登记 ${root.path}`, title: '只解除项目登记，不删除目录或 Git', onclick: async () => {
          const roots = p.roots || [];
          const index = roots.findIndex((r) => r.path === root.path);
          const nextFocus = roots[index + 1]?.path || roots[index - 1]?.path || '';
          saving = true; err.textContent = '';
          for (const button of $$('button', list)) button.disabled = true;
          add.disabled = true;
          const outcome = await removeProjectDirectory(hostID, hostApi, p, root.path, () => list.isConnected && hostFocused(hostID));
          saving = false;
          if (!list.isConnected || !hostFocused(hostID)) return;
          if (outcome.error) showError(err, outcome.error);
          paint();
          const targetRoot = outcome.removed ? nextFocus : root.path;
          const row = $$('.project-directory', list).find((x) => x.dataset.root === targetRoot);
          (row?.querySelector('button[aria-label^="解除登记"]') || add).focus();
          if (outcome.removed) toast('已解除登记；目录、文件和 Git 未改动');
        } }, '解除登记…')));
    }
    add.disabled = saving;
  };
  const add = h('button.btn', { type: 'button', onclick: async () => {
    const p = current();
    const paths = await pickFolder({ title: '添加项目共享目录', start: p.path, multi: true, hostID });
    if (!paths?.length) return;
    saving = true; err.textContent = ''; paint();
    try { await hostApi.addProjectRoots(p.id, paths); if (hostFocused(hostID)) await refreshProjectViews(); }
    catch (e) { showError(err, e); }
    finally { saving = false; paint(); }
  } }, icon('folderPlus'), '添加目录…');
  paint();
  await modal({ title: `项目目录 · ${project.name}`, body: h('div',
    h('p.hint', '所有工作区共用这些目录。不会扫描子目录；解除登记不会删除目录或 Git。'), filter, list, add, err),
    buttons: [{ label: '关闭', value: null }] });
}

// All editors await persistence before changing application state. A failed
// save leaves the dialog/draft and existing navigation records intact.
function saveButton(label, err, save) {
  return { label, primary: true, onClick: async (ctl) => {
    const btn = ctl.box.querySelector('footer .btn.primary');
    err.textContent = ''; btn.disabled = true;
    try { return await save(); }
    catch (e) { showError(err, e); return false; }
    finally { btn.disabled = false; }
  } };
}
const ADD_HOST = '__add-host__';

// The place a new project goes: the focused host when a workspace is open there,
// otherwise this Mac's own host. A host that is down stays selected (its state
// is shown); the choice never changes on its own.
function defaultProjectHost(preferred) {
  const views = hostViews();
  const ok = (id) => !!id && views.some((v) => v.id === id);
  if (ok(preferred)) return preferred;
  if (app.wsId && ok(activeHostID())) return activeHostID();
  return pageHostID();
}
// FT135-02: a create that finished after 「后台继续」 must not pull the user
// out of what they went back to: the new row shows (highlighted for a
// moment) and the toast offers 「打开」. With the dialog open it opens at once.
const FRESH_MS = 6000;
const fresh = new Set();
function land(ws, late, done, hostID = ws.hostID || activeHostID(), intent = navigationIntent()) {
  // A foreground receipt may auto-open only while its click still owns
  // navigation. A stale one uses the same explicit-open notice as a background one.
  if (!late && hostFocused(hostID) && intent()) {
    revealWorkspace(ws.id); hooks.pick(ws.id, null, hostID, { intent }); return;
  }
  if (hostFocused(hostID)) {
    fresh.add(ws.id);
    render();
    setTimeout(() => { fresh.delete(ws.id); if (hostFocused(hostID)) render(); }, FRESH_MS);
  }
  toast(done, '', { action: { label: '打开', run: () => {
    if (hostFocused(hostID)) {
      if (!app.workspaces.some((w) => w.id === ws.id)) { toast(`工作区「${ws.name}」已经不存在了`, 'warn'); return; }
      revealWorkspace(ws.id);
    }
    hooks.pick(ws.id, null, hostID);
  } } });
}

export async function newProject({ hostID: preferred } = {}) {
  let target = defaultProjectHost(preferred);
  const name = h('input.text', { id: 'np-name', 'aria-label': '项目名称', placeholder: '项目名称' });
  const path = h('input.text.code', { id: 'np-path', 'aria-label': '项目默认路径', placeholder: '选择默认目录', spellcheck: 'false' });
  const err = h('div.error-text', { role: 'alert' });
  const created = async (result, late = false) => {
    if (result?.created) {
      for (let i = 0; i < result.created.length; i++) {
        await created({ hostID: result.hostID, ...result.created[i], intent: result.intent }, late || i < result.created.length - 1);
      }
      return;
    }
    if (!result?.workspace) return;
    const hostID = result.hostID;
    if (hostFocused(hostID)) {
      app.projects.push(stampHost([result.project], hostID)[0]);
      app.workspaces.push(stampHost([result.workspace], hostID)[0]);
      hooks.workspacesChanged(result.workspace);
    } else appendCatalog(hostID, result.project, result.workspace);
    // A foreground receipt may auto-open only while its click still owns
    // navigation. Otherwise it uses the same explicit-open notice as a background one.
    if (!late && result.intent()) { hooks.pick(result.workspace.id, null, hostID, { intent: result.intent }); return; }
    fresh.add(result.workspace.id); render();
    setTimeout(() => { fresh.delete(result.workspace.id); render(); }, FRESH_MS);
    toast(`已创建项目「${result.project.name}」`, '',
      { action: { label: '打开', run: () => hooks.pick(result.workspace.id, null, hostID) } });
  };
  // Each host keeps its own typed path: an absolute path of one machine means
  // nothing on another.
  const drafts = new Map();
  const choose = h('button.btn.sm', { type: 'button' }, icon('folder'), '选择…');
  const pathLabel = h('label', { for: 'np-path' }, '默认目录');
  const pathHint = h('div.hint');
  const importer = repoImportPanel({ path, getApi: () => apiFor(target), onMode: (mode) => {
    pathLabel.textContent = mode === 'existing' ? '默认目录' : '父目录';
    path.setAttribute('aria-label', mode === 'existing' ? '项目默认路径' : '目标父目录');
    path.placeholder = mode === 'existing' ? '选择默认目录' : '选择父目录';
    pathHint.textContent = mode === 'existing' ? '只加入所选目录；不会自动导入子仓库。新项目包含一个名为 default 的工作区。'
      : '目录位于所选宿主上；新项目包含一个名为 default 的工作区。';
  } });
  const hostState = h('div.host-pick-state', { role: 'status' });
  const select = h('select.text', { id: 'np-host', 'aria-label': '项目所在位置' });
  const known = new Set(hostViews().map((v) => v.id));
  const showHost = hostViews().length > 1 || inNativeShell();
  const fillHosts = () => {
    select.replaceChildren(...hostViews().map((v) => h('option', { value: v.id }, `${v.name} · ${stateText(v)}`)),
      ...(inNativeShell() ? [h('option', { value: ADD_HOST }, '＋ 配对新远程…')] : []));
    select.value = target;
  };
  const refreshTarget = () => {
    const view = hostView(target);
    const usable = !!view?.online;
    choose.disabled = !usable;
    hostState.replaceChildren();
    if (!usable && view) {
      hostState.append(`${view.name}${stateText(view)}，连接后才能选择目录和创建项目。`);
      if (view.action) hostState.append(h('button.btn.sm', { type: 'button', onclick: () => hostAction(view.action.op, view.id) }, view.action.label));
    }
  };
  choose.addEventListener('click', async () => {
    const view = hostView(target);
    if (!view?.online) return;
    const where = view.kind === 'remote' ? `选择 ${view.name} 上的项目默认目录` : '选择项目默认目录';
    const hostID = target;
    const p = await pickFolder({ title: where, start: path.value, hostID });
    if (!p) return;
    if (hostID !== target) { drafts.set(hostID, p); return; }
    path.value = p;
    path.dispatchEvent(new Event('input', { bubbles: true }));
  });
  select.addEventListener('change', () => {
    if (select.value === ADD_HOST) { select.value = target; hostAction('add'); return; }
    drafts.set(target, path.value);
    target = select.value;
    path.value = drafts.get(target) || '';
    importer.reset();
    err.textContent = '';
    refreshTarget();
  });
  // A host that appears while the dialog is open (just paired) is the one the
  // user wants; any other change only refreshes the shown state.
  const offHosts = bus.on('hosts', () => {
    const fresh = hostViews().find((v) => !known.has(v.id));
    hostViews().forEach((v) => known.add(v.id));
    if (fresh) { drafts.set(target, path.value); target = fresh.id; path.value = ''; importer.reset(); }
    else if (!hostView(target)) { drafts.set(target, path.value); target = pageHostID(); path.value = drafts.get(target) || ''; importer.reset(); }
    fillHosts(); refreshTarget();
  });
  fillHosts(); refreshTarget();
  let result;
  try {
    result = await modal({ title: '新建项目', onLate: (r) => created(r, true),
      onDispose: () => importer.dispose(),
      body: h('div',
        showHost ? h('div.form-row', h('label', { for: 'np-host' }, '位置'), select, hostState) : null,
        h('div.form-row', h('label', { for: 'np-name' }, '项目名称'), name),
        importer.source,
        h('div.form-row', pathLabel, h('div.path-field', path, choose), pathHint), importer.body, err),
      buttons: [{ label: '取消', value: null }, saveButton('创建', err, async () => {
        // The host is fixed here, at the click: a late change in the dialog or a
        // focus move cannot send the write to another machine.
        const hostID = target, intent = navigationIntent();
        const view = hostView(hostID);
        if (!view?.online) throw new Error(`${view?.name || '该宿主'}尚未连接，连接后才能创建项目`);
        const hostApi = apiFor(hostID);
        const paths = importer.paths();
        if (importer.mode === 'existing') return { hostID, ...(await hostApi.createProject({ name: name.value.trim(), path: paths[0] })), intent };
        return { hostID, ...(await hostApi.importRepositories({ name: name.value.trim(), paths, separate: importer.separate })), intent };
      })],
    });
  } catch (error) {
    importer.dispose();
    throw error;
  } finally { offHosts(); }
  await created(result);
  return true;
}
export async function editProject(project) {
  const name = h('input.text', { id: 'ep-name', 'aria-label': '项目名称', value: project.name });
  const path = h('select.text', { id: 'ep-path', 'aria-label': '项目默认路径' }, ...(project.roots || []).map(r => h('option', { value: r.path }, r.path)));
  path.value = project.path;
  const err = h('div.error-text', { role: 'alert' });
  const saved = async (updated) => {
    if (!updated?.id) return;
    try { await refreshProjectViews(); render(); }
    catch (e) { toastError('项目已保存，刷新失败：', e); }
  };
  const updated = await modal({ title: '编辑项目', onLate: saved,
    body: h('div', h('div.form-row', h('label', { for: 'ep-name' }, '项目名称'), name),
      h('div.form-row', h('label', { for: 'ep-path' }, '默认目录'), path,
        h('div.hint', '从项目已登记目录中选择默认值。所有工作区共用目录；现有终端与编辑器保持原样。')), err),
    buttons: [{ label: '取消', value: null }, saveButton('保存', err, () => apiFor(project.hostID || activeHostID()).updateProject(project.id, { name: name.value.trim(), path: path.value }))],
  });
  await saved(updated);
}
function workspaceName(ws, hostID = activeHostID()) {
  const draft = renaming?.id === ws.id && renaming.hostID === hostID ? renaming : null;
  if (!draft) return h('span.nm', ws.name);
  const errorId = 'ws-rename-error-' + ws.id;
  const error = h('span.ws-rename-error', { id: errorId, role: 'alert' }, draft.error || '');
  const ime = createImeGuard();
  const input = h('input.ws-rename', { 'aria-label': '工作区名称', value: draft.value, spellcheck: 'false', autocomplete: 'off',
    disabled: draft.saving || undefined, dataset: { renameWs: ws.id }, 'aria-invalid': draft.error ? 'true' : undefined, 'aria-describedby': errorId,
    oninput: (e) => { draft.value = e.target.value; draft.error = ''; error.textContent = ''; e.target.removeAttribute('aria-invalid'); },
    onclick: (e) => e.stopPropagation(), ondblclick: (e) => e.stopPropagation(), onpointerdown: (e) => { draft.cancelOnBlur = false; e.stopPropagation(); },
    oncompositionstart: () => { draft.composing = true; },
    oncompositionend: (e) => {
      draft.composing = false; draft.value = e.target.value;
      // The browser delivers the final input event after compositionend.
      setTimeout(() => {
        if (renaming !== draft || draft.composing || draft.cancelOnBlur) return;
        if (draft.saveAfterComposition) { draft.saveAfterComposition = false; commitWorkspaceRename(ws, draft); }
        else if (renameRenderPending) render();
      }, 0);
    },
    onblur: () => {
      if (draft.rendering || draft.cancelOnBlur) return;
      if (draft.composing) { draft.saveAfterComposition = true; return; }
      commitWorkspaceRename(ws, draft);
    },
    onkeydown: (e) => {
      e.stopPropagation();
      // IME candidate keys and WebKit's post-composition redispatch must not
      // save or cancel the workspace rename.
      if (ime.ownsKeyDown(e)) return;
      if (e.isComposing || e.keyCode === 229 || draft.composing) return;
      if (e.key === 'Enter') { e.preventDefault(); commitWorkspaceRename(ws, draft, { refocus: true }); }
      else if (e.key === 'Escape') { e.preventDefault(); renaming = null; render(); ownRow(ws.id)?.focus(); }
    },
  });
  bindImeGuard(input, ime);
  return h('span.ws-rename-wrap', input, error);
}
const ownRow = (id) => rows().find((r) => r.dataset.ws === id && (!r.dataset.host || r.dataset.host === activeHostID()));
function focusWorkspaceRow(id) {
  requestAnimationFrame(() => {
    const active = document.activeElement;
    if (!active || active === document.body || active === document.documentElement) ownRow(id)?.focus();
  });
}
async function commitWorkspaceRename(ws, draft, { refocus = false } = {}) {
  if (renaming !== draft || draft.saving) return;
  const name = draft.value.trim();
  if (!name || name === ws.name) {
    renaming = null;
    // A blur must let the user's click reach its target before repainting.
    if (refocus) { render(); focusWorkspaceRow(ws.id); }
    else setTimeout(render, 0);
    return;
  }
  draft.saving = true; draft.error = '';
  const input = treeEl.querySelector(`.ws-rename[data-rename-ws="${CSS.escape(ws.id)}"]`);
  if (input) input.disabled = true;
  try {
    const hostID = ws.hostID || activeHostID();
    const updated = await apiFor(hostID).updateWorkspace(ws.id, { name }); // the workspace's own host (L1)
    Object.assign(ws, updated, { hostID });
    if (renaming === draft) renaming = null;
    if (hostFocused(hostID)) {
      bus.emit('workspace-updated', { ws });
      if (refocus) focusWorkspaceRow(ws.id);
    }
  } catch (e) {
    draft.saving = false; draft.error = errorLine(e);
    if (renaming === draft) render();
    toastError('重命名失败：', e);
  }
}
export function renameWorkspace(ws) {
  if (renaming?.id !== ws.id || renaming.hostID !== activeHostID()) renaming = { id: ws.id, hostID: activeHostID(), value: ws.name, saving: false, error: '' };
  revealWorkspace(ws.id);
  render();
  const input = treeEl.querySelector(`.ws-rename[data-rename-ws="${CSS.escape(ws.id)}"]`);
  input?.focus(); input?.select();
}
// `status`: the manual status the new workspace starts with (a board lane's ＋,
// workspace-status-model.js laneAddProject); `stay`: that caller is the board,
// which stays open, so the workspace is not opened (the notice offers 打开) and
// the project can be chosen here.
export async function newWorkspace(projectId = app.ws?.projectId, { status = '', stay = false } = {}) {
  if (!app.projects.length) return newProject();
  const project = app.projects.find(p => p.id === projectId) || app.projects[0];
  const picker = stay && app.projects.length > 1 ? h('select.text', { id: 'nw-project', 'aria-label': '项目' }, ...app.projects.map((p) => h('option', { value: p.id }, p.name))) : null;
  if (picker) picker.value = project.id;
  const target = () => app.projects.find((p) => p.id === picker?.value) || project;
  const name = h('input.text', { id: 'nw-name', 'aria-label': '工作区名称', placeholder: '工作区名称' });
  const err = h('div.error-text', { role: 'alert' });
  let submission = null;
  const created = async (result, late = false) => {
    if (!result?.id) return;
    const { hostID, intent } = submission;
    const ws = { ...result, hostID };
    if (hostFocused(hostID)) {
      app.workspaces.push(ws); hooks.workspacesChanged(ws);
    } else {
      const cat = catalogOf(hostID);
      if (cat) noteCatalog(hostID, cat.projects, [...cat.workspaces, ws]);
    }
    if (status) await setWorkspaceStatus(ws, status, hostID);
    land(ws, late || stay, `已创建工作区「${ws.name}」`, hostID, intent);
  };
  const result = await modal({ title: '新建工作区', onLate: (r) => created(r, true), body: h('div',
    picker ? null : h('p', project.name),
    // The name comes first in the DOM: the dialog starts on its first field.
    h('div.form-row', h('label', { for: 'nw-name' }, '工作区名称'), name),
    picker ? h('div.form-row', h('label', { for: 'nw-project' }, '项目'), picker) : null,
    h('p.hint', '共用项目目录，会话与布局独立。'),
    status ? h('p.hint', newWorkspaceStatusHint(status)) : null, err),
    buttons: [{ label: '取消', value: null }, saveButton('创建', err, () => {
      const selected = target();
      // The host and the navigation generation are fixed at the click: a late
      // focus move cannot send the write elsewhere or let the receipt navigate.
      submission = { hostID: selected.hostID || activeHostID(), intent: navigationIntent() };
      return apiFor(submission.hostID).createWorkspace({ projectId: selected.id, name: name.value.trim() });
    })],
  });
  await created(result);
  return true;
}
