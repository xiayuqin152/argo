// 「总览」card wall (docs/api.md v1.22 #14): every Agent of every workspace,
// waiting/error first. GET /api/agents without ws returns all; a click opens
// that workspace's context and focuses the Agent's terminal. The pure parts
// live in overview-model.js. Opened from the away summary (FT5-01), it shows
// only the cards whose state started after the user left, until 「显示全部」.
//
// Keyboard (EX1-04): ←/→ and j/k step through the cards in drawn order, ↑/↓
// move in the grid, 1–9 open the first nine, e/w jump to the next 出错/等你回答
// card, typing (or /) filters by title, workspace, context and activity.
// Sort (FT36-03) and filter live for one opening only.
//
// OVF: project/state/MR chips combine with that text query. They persist for
// this window (sessionStorage, so a reload keeps them), a chip's number is the
// cards clicking it would show under the other conditions, and 「清除过滤」 (or
// Esc) shows everything again. Chips are ordinary buttons: Tab reaches them,
// Enter/Space toggles.
import { h, icon, bus, cliLogo, cliLabel, debounce, timeTag, morph, memoChildren, asset, ensureStylesheet } from './util.js';
import { apiFor } from './api.js';
import { activeHostID, hostDirectory, sameHostID, normHostID } from './host-client.js';
import { catalogOf } from './hosts.js';
import { app } from './state.js';
import { contextLabel } from './contexts.js';
import { markSeen, keepUnread } from './seen-all.js';
import { waitingSeenRead } from './waiting-seen-reads.js';
import { contextMenu, toast } from './ui.js';
import { openAddMenu } from './terminals.js';
import { closeAgentTerminal, newWorkspace } from './sidebar.js';
import { createImeGuard, bindImeGuard, isImeOwned } from './ime.js';
import { attentionKind } from './agentstate.js';
import { attentionCounts, groupByWorkspace, filterAgents, sortCards, SORTS, usageLine, cardClock, nextMatching, spatialTarget,
  OVERVIEW_STATES, MR_FILTERS, filterAndCountCards, hasFilters, sanitizeFilters, loadOverviewFilters, saveOverviewFilters, projectOptions, stateBucket,
  HOST_SCOPES, HOST_SCOPE_ALL, HOST_SCOPE_CURRENT, HOST_CONCURRENCY, HOST_TIMEOUT_MS, HOST_RESULT_LIMIT,
  sanitizeHostScope, loadOverviewHostScope, saveOverviewHostScope, agentKey, projectKey, splitProjectKey, mergeHostCards, capHostCards,
  hostResultCurrent, mapLimit, hostOptions } from './overview-model.js';
import { changedSince } from './away-model.js';
import { askRiskClass } from './effects-model.js';
import { uiStatus, stateLabel, asking as endsWithQuestion, wakeupOf, wakeupText } from './agentstate.js';
import { agentDisplayStatus, agentDisplayText } from './sidebar-model.js';
import { count } from './perf.js';
import { statusText } from './status-words.js';
import { interruptAgent, interruptItem, openInterruptPicker } from './interrupt.js';
import { captureFocusTarget, restoreFocus } from './focus.js';
import { unmanagedAgents } from './manual-agents.js';
import { terminalContinueChip } from './terminal-continue.js';
import { terminalContinueText } from './terminal-continue-model.js';
import { openWorkspaceDetails } from './workspace-notes.js';
import { WORKSPACE_STATUSES, filterAndCountWorkspaces, hasWorkspaceBoardFilters, sanitizeWorkspaceBoardFilters, groupWorkspaceLanes, laneAddProject, laneAddTitle, workspaceCompletionHint, writeWorkspaceDrag, hasWorkspaceDrag, readWorkspaceDrag, readWorkspaceDragHost, workspaceDropPlan, workspaceStatusLabel } from './workspace-status-model.js';
import { workspaceStatusItems, workspaceStatusMark, setWorkspaceStatus } from './workspace-status.js';

let overlay = null, bodyEl = null, summaryEl = null, seenEl = null, filterEl = null, filtersEl = null, sortEl = null, hostScopeEl = null, stopAllBtn = null, viewAgentsBtn = null, viewBoardBtn = null;
let lastShown = []; // the cards the wall shows now (FT51-02)
let pickFn = null, pickWorkspaceFn = null, mrSource = null, open = false, loading = false, pending = false, pendingForceAll = false, error = '';
let loadController = null;
let agents = [], loaded = false;
// OVF-ALL: one result per host, kept apart so a host that is down or slow
// never empties the others. `agents` is the merged list of the current scope.
const hostResults = new Map(); // hostID -> { status, name, error, agents, truncated, total, agentsEtag, agentsData, terminalsEtag, terminalsData, fetchedAt }
const REMOTE_REFRESH_MS = 5000;
let hostScope = HOST_SCOPE_CURRENT;
let viewMode = 'agents'; // agents keeps the existing derived-state wall; board is manual workspaces
let boardFilters = sanitizeWorkspaceBoardFilters(null);
let away = null; // { since, kind } while filtered to the away summary
let prevFocus = null, prevTarget = null; // A-04: where the keyboard was before the overview opened
let seq = 0;
let only = null; // 'error' / 'exited' while opened from a grouped error / exit notice
let landing = null; // EX1-03: the run the next render focuses (status bar click)
let query = '', sortBy = 'attention';
// OVF: this window's chosen project/state/MR filters (survive a reload).
const filterStore = (() => { try { return globalThis.sessionStorage; } catch { return null; } })();
let filters = loadOverviewFilters(filterStore);
hostScope = loadOverviewHostScope(filterStore);
if (hostScope !== HOST_SCOPE_ALL && filters.hosts.length) filters = sanitizeFilters({ ...filters, hosts: [] });
let clock = 0, launching = false;
const ime = createImeGuard();
const visible = () => open && !document.hidden && !document.getElementById?.('main')?.classList?.contains?.('settings-active');
const scheduledUpdates = [];

export function initOverview({ host, pick, pickWorkspace, mr } = {}) {
  if (overlay) return;
  pickFn = pick || null;
  pickWorkspaceFn = pickWorkspace || null;
  // OVF: {available(), info(cwd)} from the internal adapter (main.js). Absent
  // on a page without that capability: the MR facet is hidden and no MR filter
  // is ever applied.
  mrSource = mr || null;
  summaryEl = h('div.ov-summary', { 'aria-live': 'polite' });
  seenEl = h('span.ov-seen-slot');
  bodyEl = h('div.ov-body');
  filtersEl = h('div.ov-filters', { role: 'group', 'aria-label': '过滤 Agent' });
  stopAllBtn = h('button.btn.sm', { type: 'button', hidden: true, title: '选择要打断的运行中 Agent（可多选）', onclick: () => openInterruptPicker() }, icon('stop'), '打断…');
  const applyQueryDebounced = debounce(() => {
    if (!open) return;
    query = filterEl.value.trim();
    render();
  }, 60);
  scheduledUpdates.push(applyQueryDebounced);
  filterEl = h('input.ov-filter', { type: 'search', placeholder: '筛选（直接打字）', 'aria-label': '筛选 Agent：标题、工作区、上下文或当前动作', spellcheck: 'false',
    oninput: () => {
      if (agents.length > 60) applyQueryDebounced();
      else { applyQueryDebounced.cancel(); query = filterEl.value.trim(); render(); }
    } });
  bindImeGuard(filterEl, ime);
  sortEl = h('select.ov-sort', { 'aria-label': '排序', title: '排序（只对这次打开有效）', onchange: () => { sortBy = sortEl.value; render(); } },
    ...SORTS.map((x) => h('option', { value: x.key }, x.label)));
  // OVF-ALL: 当前主机 is the wall as it always was; 全部主机 adds the other
  // hosts' cards. The control is hidden while the page has only its own host,
  // so a single-host page looks and behaves unchanged.
  hostScopeEl = h('select.ov-scope', { 'aria-label': '主机范围', title: '主机范围（本窗口保留）', onchange: () => setHostScope(hostScopeEl.value) },
    ...HOST_SCOPES.map((x) => h('option', { value: x.key }, x.label)));
  viewAgentsBtn = h('button.ov-view', { type: 'button', dataset: { view: 'agents' }, 'aria-pressed': 'true', onclick: () => setViewMode('agents') }, 'Agent');
  viewBoardBtn = h('button.ov-view', { type: 'button', dataset: { view: 'board' }, 'aria-pressed': 'false', onclick: () => setViewMode('board') }, '工作区看板');
  overlay = h('section#overview', { 'data-native-overlay': true, hidden: true, role: 'region', 'aria-label': '总览', tabindex: '-1', 'aria-keyshortcuts': '/ e w s u' },
    h('div.ov-head',
      h('h2', '总览'),
      summaryEl,
      seenEl,
      h('span.fill'),
      h('div.ov-view-switch', { role: 'group', 'aria-label': '总览视图' }, viewAgentsBtn, viewBoardBtn),
      filterEl,
      hostScopeEl,
      sortEl,
      stopAllBtn,
      h('button.icon-btn', { type: 'button', title: '刷新', 'aria-label': '刷新总览', onclick: () => load({ manual: true }) }, icon('refresh')),
      h('button.icon-btn', { type: 'button', title: '关闭 (Esc)', 'aria-label': '关闭总览', onclick: () => closeOverview() }, icon('x'))),
    filtersEl,
    bodyEl);
  host.append(overlay);
  refreshScopeOptions();
  const observe = (events, update, delay) => {
    const scheduled = debounce(update, delay);
    scheduledUpdates.push(scheduled);
    for (const event of events) bus.on(event, () => { if (visible()) scheduled(); });
  };
  observe(['agents', 'terminals-changed'], () => load({ forceAll: false }), 200);
  // Optimistic seen writes mutate client cards before POST /seen finishes;
  // clear cached ETags for that host so a recovery GET never validates a stale 304.
  bus.on('agent-seen', ({ hostID } = {}) => {
    const r = hostResults.get(hostID || activeHostID());
    if (r) { r.agentsEtag = ''; r.terminalsEtag = ''; }
  });
  bus.on('seen-marked', ({ items } = {}) => {
    if (!Array.isArray(items) || !items.length) return;
    let touched = false;
    for (const { run, hostID, at } of items) {
      if (!run) continue;
      for (const [key, r] of hostResults) {
        if (!r || !sameHostID(key, hostID || activeHostID())) continue;
        r.agentsEtag = '';
        r.fetchedAt = 0;
        for (const list of [r.agentsData, r.agents]) {
          if (!Array.isArray(list)) continue;
          for (const c of list) {
            if (c?.run === run && c.state === 'done' && c.stateStartedAt === at) {
              c.unread = false;
              if (c.attention === 2) c.attention = 0;
            }
          }
        }
        touched = true;
      }
    }
    if (loading) { pending = true; pendingForceAll = true; }
    if (touched && loaded) {
      syncAgents();
      if (visible()) render();
    }
  });
  bus.on('seen-undone', ({ hostIDs } = {}) => {
    const targets = Array.isArray(hostIDs) && hostIDs.length ? hostIDs : [activeHostID()];
    let touched = false;
    for (const [key, r] of hostResults) {
      if (!r || !targets.some((h) => sameHostID(key, h))) continue;
      r.agentsEtag = '';
      r.fetchedAt = 0;
      if (Array.isArray(r.agentsData)) keepUnread(r.agentsData, key);
      if (Array.isArray(r.agents)) keepUnread(r.agents.filter((a) => !a?.unmanaged), key);
      touched = true;
    }
    if (loading) { pending = true; pendingForceAll = true; }
    if (touched && loaded) {
      syncAgents();
      if (visible()) render();
    }
  });
  bus.on('terminal-seen', ({ hostID } = {}) => {
    const r = hostResults.get(hostID || activeHostID());
    if (r) r.terminalsEtag = '';
  });
  bus.on('remote-terminal-closed', ({ hostID } = {}) => {
    if (!hostID) return;
    let touched = false;
    for (const [key, r] of hostResults) {
      if (!r || !sameHostID(key, hostID)) continue;
      r.agentsEtag = '';
      r.terminalsEtag = '';
      r.fetchedAt = 0;
      touched = true;
    }
    if (!touched) return;
    if (loading) { pending = true; pendingForceAll = true; }
    else if (visible() && hostScope === HOST_SCOPE_ALL) load({ forceAll: false });
  });
  // The sidebar's MR badges are the only MR source (no extra read here): when
  // a batch lands or its account scope changes, redraw the MR counts.
  // Other hosts' catalogs only update workspace names and project chips.
  observe(['mr-badges', 'hosts-catalog'], render, 100);
  bus.on('host', () => {
    // A host move starts a new generation: a read that started before it must
    // not land in the new view. In 全部主机 the other hosts' data stays; only
    // the focused host's identity changed.
    ++seq;
    loadController?.abort();
    if (hostScope !== HOST_SCOPE_ALL) { hostResults.clear(); agents = []; loaded = false; error = ''; }
    if (visible()) { render(); load(); }
  });
  // The directory itself changed (a host connected, dropped or was added):
  // 全部主机 must follow it, and a one-host page keeps the control hidden.
  observe(['hosts'], () => {
    refreshScopeOptions();
    render();
    load({ forceAll: false });
  }, 100);
  observe(['workspace', 'workspace-updated', 'workspace-lists'], render, 0);
  document.addEventListener('visibilitychange', () => {
    if (!open) return;
    if (document.hidden) pauseOverview(); else resumeOverview();
  });
  // FT32-05: a launch from the empty wall focuses the new terminal, which
  // sits under this overlay; show it instead of typing into a hidden pane.
  document.addEventListener('focusin', (e) => {
    if (!open || !launching || !host.contains(e.target) || overlay.contains(e.target)) return;
    launching = false;
    closeOverview();
  });
}

// only: 'error' / 'exited' from a grouped notice; away: the away summary;
// focus: the card to land on once it is drawn (EX1-03). The status bar's
// allProjects entry always opens this host's complete Agent wall, including
// when a previous opening left board mode, filters or all-host scope selected.
export function openOverview({ only: o = null, away: filter = null, focus = null, allProjects = false } = {}) {
  if (!overlay) return false;
  ensureStylesheet('overview', asset('/css/overview.css'));
  const prevMode = viewMode;
  const prevScope = hostScope;
  const prevHasFilters = hasFilters(filters);
  if (allProjects || o || filter || focus) viewMode = 'agents';
  if (allProjects) {
    filters = sanitizeFilters(null);
    saveOverviewFilters(filterStore, filters);
    setHostScope(HOST_SCOPE_CURRENT, { reload: false });
  }
  landing = focus;
  const refilter = filter !== away || o !== only;
  away = filter;
  only = o;
  if (open) {
    bus.emit('overview-visibility', true);
    if (visible()) {
      if (hostScope !== prevScope && !loaded) void load();
      else if (refilter || focus || viewMode !== prevMode || hostScope !== prevScope || (allProjects && prevHasFilters)) render();
      else refreshHeader();
      if (!overlay.contains(document.activeElement)) overlay.focus();
    }
    return true;
  }
  open = true;
  bus.emit('overview-visibility', true);
  prevFocus = document.activeElement;
  prevTarget = captureFocusTarget(prevFocus);
  query = ''; sortBy = 'attention'; launching = false;
  filterEl.value = ''; sortEl.value = sortBy;
  overlay.hidden = false;
  document.addEventListener('keydown', onKey, true);
  overlay.focus();
  resumeOverview();
  return true;
}

function syncClock() {
  clockNodes = visible() && !boardMode() ? [...bodyEl.querySelectorAll('[data-clock]')] : [];
  for (const node of clockNodes) {
    const cardEl = node.parentElement?.classList?.contains('ov-card') ? node.parentElement : node.closest('.ov-card');
    node._card = cardEl || null;
    if (cardEl) cardEl._clockEl = node;
  }
  if (clockNodes.length > 0) {
    if (!clock) clock = setInterval(tick, 1000);
  } else if (clock) {
    clearInterval(clock);
    clock = 0;
  }
}

let clockNodes = [];

function resumeOverview() {
  if (!visible()) return;
  refreshScopeOptions();
  // The last list paints at once in the reset sort/filter (not the previous
  // opening's); before any read there is nothing to paint, not 「还没有 Agent」.
  if (loaded) { syncAgents(); render(); }
  else syncClock();
  load();
}

function pauseOverview() {
  // In-flight replies may finish, but this view no longer owns their queued
  // hosts/secondary reads. Reopening requests one fresh snapshot.
  ++seq;
  loadController?.abort();
  pending = false;
  pendingForceAll = false;
  clearInterval(clock); clock = 0;
  clockNodes = [];
  for (const scheduled of scheduledUpdates) scheduled.cancel();
}

// `restore: false` when a picked card moves the focus to its terminal itself.
export function closeOverview({ restore = true } = {}) {
  if (!open) return false;
  open = false;
  pauseOverview();
  const had = overlay.contains(document.activeElement);
  only = null;
  away = null;
  landing = null;
  launching = false;
  overlay.hidden = true;
  document.removeEventListener('keydown', onKey, true);
  bus.emit('overview-visibility', false);
  const prev = prevFocus, target = prevTarget;
  prevFocus = prevTarget = null;
  if (restore && (had || document.activeElement === document.body)) restoreFocus(prev, target);
  return true;
}

export const overviewOpen = () => open;

export function toggleOverview() {
  return open ? closeOverview() : openOverview();
}

const boardMode = () => viewMode === 'board';
function setViewMode(mode) {
  if (mode !== 'agents' && mode !== 'board') return;
  viewMode = mode;
  query = '';
  filterEl.value = '';
  render();
}

// A card the data dropped while the pointer held the wall stays as an inert
// shell (the inert attribute sits on its grid cell).
const cards = () => [...bodyEl.querySelectorAll('.ov-card')].filter((c) => !c.closest('[inert]'));
const consume = (e) => { e.preventDefault(); e.stopPropagation(); };

function setQuery(text) {
  filterEl.value = text;
  query = text.trim();
  render();
}

// ---------- OVF: project / state / MR filters ----------
const facetOf = { project: 'projects', host: 'hosts', state: 'states', mr: 'mrs' };
const selected = (facet, key) => filters[facetOf[facet]].includes(key);

function toggleFacet(facet, key) {
  const field = facetOf[facet];
  filters = sanitizeFilters({ ...filters, [field]: selected(facet, key) ? filters[field].filter((x) => x !== key) : [...filters[field], key] });
  saveOverviewFilters(filterStore, filters);
  render();
}

// 「清除过滤」 clears every condition, the text query included: one click shows
// the whole wall. The away/only scopes have their own 「显示全部」. The host
// choice is shared by both views, so the board clears it too.
function clearFilters() {
  if (boardMode()) {
    boardFilters = sanitizeWorkspaceBoardFilters(null);
    if (filters.hosts.length) {
      filters = sanitizeFilters({ ...filters, hosts: [] });
      saveOverviewFilters(filterStore, filters);
    }
  } else {
    filters = sanitizeFilters(null);
    saveOverviewFilters(filterStore, filters);
  }
  filterEl.value = '';
  query = '';
  render();
}

const UPPER_OVERLAY = '.dialog, .palette, .backdrop, .menu, .ws-details-pop, .ports-pop, .tbs, .plan-pop, .usage-pop, .panel-shade:not([hidden]), #activity-timeline:not([hidden]), [role="dialog"]:not([hidden])';
const hasUpperOverlay = () => [...document.querySelectorAll(UPPER_OVERLAY)]
  .some((el) => !el.closest('[hidden], #terminal-grid'));

function onKey(e) {
  if (hasUpperOverlay()) return; // a dialog, popover or menu above us owns the keys
  const t = e.target;
  const inFilter = t === filterEl;
  if (inFilter && ime.ownsKeyDown(e)) return;
  if (e.key === 'Escape') {
    if (e.defaultPrevented || e.metaKey || e.ctrlKey || e.altKey || isImeOwned(e)) return;
    const active = document.activeElement;
    const activeOutside = active && active !== document.body && active !== document.documentElement && !overlay.contains(active);
    const targetOutside = t && t !== document && t !== document.body && t !== document.documentElement && !overlay.contains(t);
    if (activeOutside || targetOutside) return;
    consume(e);
    // Text first, then the structured chips, then close.
    if (filterEl.value) setQuery('');
    else if (boardMode() ? (hasWorkspaceBoardFilters(boardFilters) || filters.hosts.length) : hasFilters(filters)) clearFilters();
    else closeOverview();
    return;
  }
  if (!overlay.contains(document.activeElement) || e.metaKey || e.ctrlKey || e.altKey) return;
  const key = e.key;
  if (inFilter) {
    if (key === 'ArrowDown' || key === 'Enter') {
      const list = cards();
      if (list.length) {
        consume(e);
        if (key === 'ArrowDown') list[0].focus();
        else list[0].click();
      }
    }
    return;
  }
  // Only the wall itself and its cards take the letter keys; the head's
  // buttons and the sort select keep their own.
  if (t !== overlay && !t.classList?.contains('ov-card')) return;
  if (key === '/') { consume(e); filterEl.focus(); filterEl.select(); return; }
  if (key === 'Process' || e.keyCode === 229) { filterEl.focus(); return; }
  const needsCards = key === 'ArrowRight' || key === 'j' || key === 'ArrowLeft' || key === 'k'
    || key === 'ArrowDown' || key === 'ArrowUp' || key === 'Home' || key === 'End'
    || /^[1-9]$/.test(key) || key === 'e' || key === 'w' || key === 's' || key === 'u'
    || key === 'ContextMenu' || (key === 'F10' && e.shiftKey);
  if (!needsCards) {
    if (key.length === 1 && key !== ' ' && !e.isComposing) {
      // Typing starts the filter; the key lands in the field, not on the card.
      consume(e);
      filterEl.focus();
      setQuery(filterEl.value + key);
    }
    return;
  }
  const list = cards();
  const i = list.indexOf(t);
  const go = (n) => { if (n >= 0 && list[n]) { consume(e); list[n].focus(); } };
  const jump = (kind, none) => {
    consume(e);
    const n = nextMatching(list, i, (c) => attentionKind(c._x.agent) === kind);
    if (n < 0) toast(none); else list[n].focus();
  };
  if (key === 'ArrowRight' || key === 'j') go(i < 0 ? 0 : Math.min(i + 1, list.length - 1));
  else if (key === 'ArrowLeft' || key === 'k') go(i < 0 ? list.length - 1 : Math.max(i - 1, 0));
  else if (key === 'ArrowDown' || key === 'ArrowUp') {
    if (i < 0) { go(key === 'ArrowDown' ? 0 : list.length - 1); return; }
    consume(e);
    go(spatialTarget(list.map((c) => c.getBoundingClientRect()), i, key === 'ArrowDown' ? 'down' : 'up'));
  }
  else if (key === 'Home') go(0);
  else if (key === 'End') go(list.length - 1);
  else if (/^[1-9]$/.test(key)) { const c = list[Number(key) - 1]; if (c) { consume(e); c.click(); } }
  else if (key === 'e') jump('error', '没有出错的 Agent');
  else if (key === 'w') jump('waiting', '没有等你的 Agent');
  else if (key === 's') jump('stuck', '没有卡住的 Agent');
  else if (key === 'u') jump('unread', '没有做完未看的 Agent');
  else if (key === 'ContextMenu' || (key === 'F10' && e.shiftKey)) {
    if (i < 0) return;
    consume(e);
    const r = t.getBoundingClientRect();
    t._x?.menu(r.left + 12, r.top + 24);
  }
}

// Live time lines: text only, no re-render.
function tick() {
  const now = Date.now();
  for (const n of clockNodes) n._x?.tick(now, n);
}

// ---------- OVF-ALL: host scope and per-host reads ----------
// The control appears only when the page has more than its own host; with one
// host the wall stays exactly the single-host wall it was.
function refreshScopeOptions() {
  if (!hostScopeEl) return;
  const many = hostDirectory().list().length > 1;
  hostScopeEl.hidden = !many;
  if (!many && hostScope !== HOST_SCOPE_CURRENT) setHostScope(HOST_SCOPE_CURRENT, { reload: false });
  hostScopeEl.value = hostScope;
}

function hasCachedScope() {
  if (hostScope !== HOST_SCOPE_ALL) {
    const r = hostResults.get(activeHostID());
    return !!r && (r.status === 'ok' || r.status === 'partial');
  }
  const entries = hostDirectory().list();
  return entries.length > 0 && entries.every((e) => hostResults.has(e.id));
}

function setHostScope(next, { reload = true } = {}) {
  const scope = sanitizeHostScope(next);
  if (scope === hostScope) return;
  ++seq;
  loadController?.abort();
  pending = false;
  pendingForceAll = false;
  hostScope = scope;
  saveOverviewHostScope(filterStore, scope);
  // A host filter means nothing in the single-host view; drop it so switching
  // back later cannot hide the wall behind a chip the user cannot see.
  if (scope !== HOST_SCOPE_ALL && filters.hosts.length) {
    filters = sanitizeFilters({ ...filters, hosts: [] });
    saveOverviewFilters(filterStore, filters);
  }
  agents = [];
  error = '';
  loaded = hasCachedScope();
  syncAgents();
  render();
  if (reload) load();
}
const hostEntry = (hostID) => hostDirectory().list().find((e) => sameHostID(e.id, hostID)) || null;
const hostNameOf = (hostID) => hostEntry(hostID)?.name || hostID || '未知主机';
const hostNameFrom = (ctx, hostID) => ctx ? (ctx.hostNameMap.get(normHostID(hostID)) || hostID || '未知主机') : hostNameOf(hostID);

// Workspaces of one host: the focused host's live lists, any other host's
// catalog (the sidebar keeps one per host), so group headers and project chips
// keep their names in 全部主机.
function workspacesFor(hostID, activeHost = activeHostID()) {
  if (sameHostID(hostID, activeHost)) return app.workspaces.map((w) => ({ ...w, hostID }));
  const cat = catalogOf(hostID);
  return (cat?.workspaces || []).map((w) => ({ ...w, hostID }));
}
const knownWorkspaces = (ctx) => (ctx ? ctx.hostEntries : hostDirectory().list()).flatMap((e) => workspacesFor(e.id, ctx ? ctx.activeHost : activeHostID()));

// OVF-ALL board: the focused host keeps its live list (current-host behavior is
// unchanged); 全部主机 adds every other online host's catalog. An offline host
// contributes no lanes — its reason is its host row above the board.
function boardWorkspaces(ctx) {
  const activeHost = ctx ? ctx.activeHost : activeHostID();
  if (hostScope !== HOST_SCOPE_ALL) return app.workspaces.map((w) => ({ ...w, hostID: w.hostID || activeHost }));
  const entries = ctx ? ctx.hostEntries : hostDirectory().list();
  return entries.filter((e) => e.state !== 'offline').flatMap((e) => workspacesFor(e.id, activeHost));
}
const wsHostOf = (ws) => ws.hostID || activeHostID();
// Project names are host-scoped too: a project id from another host must not
// borrow the focused host's name.
function boardProjectName(hostID, projectId) {
  const projects = sameHostID(hostID, activeHostID()) ? app.projects : (catalogOf(hostID)?.projects || []);
  return projects.find((p) => p.id === projectId)?.name || '未知项目';
}
function boardProjectNameFrom(ctx, hostID, projectId) {
  if (!ctx) return boardProjectName(hostID, projectId);
  const key = normHostID(hostID);
  let map = ctx.projectNameMaps.get(key);
  if (!map) {
    const projects = sameHostID(hostID, ctx.activeHost) ? app.projects : (catalogOf(hostID)?.projects || []);
    map = new Map();
    for (const p of projects) if (!map.has(p.id)) map.set(p.id, p.name);
    ctx.projectNameMaps.set(key, map);
  }
  return map.get(projectId) || '未知项目';
}

// The merged cards of the current scope. A host that failed contributes no
// cards and keeps its own error row; the others are untouched.
function syncAgents() {
  if (hostScope !== HOST_SCOPE_ALL) {
    const r = hostResults.get(activeHostID());
    agents = r && (r.status === 'ok' || r.status === 'partial') ? r.agents : [];
    return;
  }
  const entries = hostDirectory().list();
  const results = entries.map((e) => {
    const r = hostResults.get(e.id);
    return r ? { hostID: e.id, name: e.name, ...r } : null;
  }).filter(Boolean);
  agents = mergeHostCards(results).agents;
}

async function load({ forceAll = true, manual = false } = {}) {
  if (!visible()) return;
  // Coalesce passive calls while one read is in flight without bumping `seq`, so
  // an in-flight read for the same host and scope still commits when it lands
  // while `pending` schedules one follow-up refresh. Explicit user refreshes and
  // host/scope/visibility transitions bump `seq` and abort `loadController`.
  if (loading) {
    if (manual) {
      ++seq;
      loadController?.abort();
    }
    pending = true;
    if (forceAll) pendingForceAll = true;
    return;
  }
  const my = ++seq;
  const ctl = new AbortController();
  loadController = ctl;
  loading = true;
  let changed = true;
  try {
    if (hostScope === HOST_SCOPE_ALL) changed = await loadAllHosts(my, { forceAll, signal: ctl.signal });
    else changed = await loadCurrentHost(my, ctl.signal);
    if (my === seq && visible() && (changed || !loaded)) {
      syncAgents();
      loaded = true;
      render();
    }
  } finally {
    if (loadController === ctl) loadController = null;
    loading = false;
    if (pending) {
      const nextForceAll = pendingForceAll;
      pending = false;
      pendingForceAll = false;
      if (visible()) void load({ forceAll: nextForceAll });
    }
  }
}

async function loadCurrentHost(my, signal) {
  const hostID = activeHostID(), hostApi = apiFor(hostID);
  const prev = hostResults.get(hostID);
  const prevAgentsEtag = prev && (prev.status === 'ok' || prev.status === 'partial') ? prev.agentsEtag || '' : '';
  const prevTermsEtag = prev && prev.status === 'ok' ? prev.terminalsEtag || '' : '';
  try {
    const envelope = await waitingSeenRead(hostID, async () => {
      const [agentsRes, termsRes] = await Promise.all([
        hostApi.agents(undefined, { signal, conditional: { etag: prevAgentsEtag } }),
        hostApi.terminals(undefined, undefined, { signal, conditional: { etag: prevTermsEtag } }),
      ]);
      const isEnv = (v) => !!v && typeof v === 'object' && 'notModified' in v;
      const agents304 = isEnv(agentsRes) && !!agentsRes.notModified && Array.isArray(prev?.agentsData);
      const terms304 = isEnv(termsRes) && !!termsRes.notModified && Array.isArray(prev?.terminalsData);
      const agentsBlanked = agents304 && !!prevAgentsEtag && agentsRes.etag === '';
      const termsBlanked = terms304 && !!prevTermsEtag && termsRes.etag === '';
      return {
        agents304,
        terms304,
        agentsBlanked,
        termsBlanked,
        agentsEtag: agents304 ? (agentsBlanked ? '' : (agentsRes.etag || prevAgentsEtag)) : (isEnv(agentsRes) ? agentsRes.etag || '' : ''),
        terminalsEtag: terms304 ? (termsBlanked ? '' : (termsRes.etag || prevTermsEtag)) : (isEnv(termsRes) ? termsRes.etag || '' : ''),
        list: agents304 ? prev.agentsData : (isEnv(agentsRes) ? agentsRes.data : agentsRes),
        terminals: terms304 ? prev.terminalsData : (isEnv(termsRes) ? termsRes.data : termsRes),
      };
    }, (env) => {
      const clone = (v) => (typeof structuredClone === 'function' ? structuredClone(v) : JSON.parse(JSON.stringify(v)));
      env.agentsEtag = '';
      env.terminalsEtag = '';
      env.agents304 = false;
      env.terms304 = false;
      env.list = Array.isArray(env.list) ? clone(env.list) : env.list;
      env.terminals = Array.isArray(env.terminals) ? clone(env.terminals) : env.terminals;
      return [env.list, env.terminals];
    });
    if (!hostResultCurrent({ gen: my, loadGen: seq, hostID, scope: HOST_SCOPE_CURRENT, activeHostID: activeHostID() })) return false;
    const curPrev = hostResults.get(hostID);
    const agentsInvalidated = envelope.agents304 && (envelope.agentsBlanked || (!!prevAgentsEtag && curPrev?.agentsEtag !== prevAgentsEtag));
    const termsInvalidated = envelope.terms304 && (envelope.termsBlanked || (!!prevTermsEtag && curPrev?.terminalsEtag !== prevTermsEtag));
    if (agentsInvalidated) envelope.agentsEtag = '';
    if (termsInvalidated) envelope.terminalsEtag = '';
    if (agentsInvalidated || termsInvalidated) {
      if (typeof pending !== 'undefined') { pending = true; pendingForceAll = true; }
    }
    const now = Date.now();
    if (envelope.agents304 && envelope.terms304 && prev?.status === 'ok') {
      if (agentsInvalidated || termsInvalidated) {
        if (curPrev) {
          if (agentsInvalidated) curPrev.agentsEtag = '';
          if (termsInvalidated) curPrev.terminalsEtag = '';
          curPrev.fetchedAt = 0;
        }
        error = '';
        return false;
      }
      prev.agentsEtag = envelope.agentsEtag;
      prev.terminalsEtag = envelope.terminalsEtag;
      prev.fetchedAt = now;
      error = '';
      return false;
    }
    // The wall spans every workspace. Unmanaged CLIs have terminal IDs but
    // no managed run; give their cards stable keys without inventing a run
    // for managed actions such as interrupts/checkpoints.
    const rawAgents = Array.isArray(envelope.list) ? envelope.list : [];
    const rawTerms = Array.isArray(envelope.terminals) ? envelope.terminals : [];
    const managed = keepUnread(rawAgents, hostID);
    const extra = unmanagedAgents(rawTerms, managed).map((a) => ({
      ...a, run: 'unmanaged:' + a.terminal, profile: a.name || a.engine, unmanaged: true,
    }));
    const extraTerms = extra.length ? new Set(extra.map((a) => a.terminal)) : null;
    const activeManaged = extraTerms ? managed.filter((a) => !extraTerms.has(a?.terminal)) : managed;
    const capped = capHostCards([...activeManaged, ...extra].map((a) => ({ ...a, hostID })));
    hostResults.set(hostID, {
      status: 'ok', name: hostNameOf(hostID), error: '', agents: capped.agents, truncated: capped.dropped, total: activeManaged.length + extra.length,
      agentsEtag: envelope.agentsEtag, agentsData: rawAgents, terminalsEtag: envelope.terminalsEtag, terminalsData: rawTerms, fetchedAt: (agentsInvalidated || termsInvalidated) ? 0 : now,
    });
    error = '';
    return true;
  } catch (e) {
    if (!hostResultCurrent({ gen: my, loadGen: seq, hostID, scope: HOST_SCOPE_CURRENT, activeHostID: activeHostID() })) return false;
    // The focused host failing is the single-host wall's existing error state.
    hostResults.set(hostID, { status: 'error', name: hostNameOf(hostID), error: e.message || '读取失败', agents: [] });
    error = e.message || '读取失败';
    return true;
  }
}

// One host of 全部主机. The Agent list is the host's own cards; a failed
// terminal read only means its hand-started CLIs are unknown, so the managed
// cards still show and the host gets a partial row saying so.
async function loadOneHost(entry, my, hostIDs, signal) {
  if (!visible() || my !== seq || signal?.aborted) return false;
  const hostID = entry.id, hostApi = apiFor(hostID);
  const ctl = new AbortController();
  const onAbort = () => ctl.abort();
  if (signal) {
    if (signal.aborted) ctl.abort();
    else signal.addEventListener('abort', onAbort, { once: true });
  }
  const timer = setTimeout(() => ctl.abort(), HOST_TIMEOUT_MS);
  const current = () => hostResultCurrent({ gen: my, loadGen: seq, hostID, scope: HOST_SCOPE_ALL, hosts: hostIDs });
  const prev = hostResults.get(hostID);
  const prevAgentsEtag = prev && (prev.status === 'ok' || prev.status === 'partial') ? prev.agentsEtag || '' : '';
  const prevTermsEtag = prev && prev.status === 'ok' ? prev.terminalsEtag || '' : '';
  try {
    const envelope = await waitingSeenRead(hostID, async () => {
      let partial = '';
      const agentsP = hostApi.agents(undefined, { signal: ctl.signal, conditional: { etag: prevAgentsEtag } });
      const termsP = hostApi.terminals(undefined, undefined, { signal: ctl.signal, conditional: { etag: prevTermsEtag } }).catch((e) => {
        partial = e?.name === 'AbortError'
          ? `读取超时（${Math.round(HOST_TIMEOUT_MS / 1000)} 秒）`
          : `终端列表读取失败：${e?.message || e}`;
        return null;
      });
      const [agentsRes, termsRes] = await Promise.all([agentsP, termsP]);
      const isEnv = (v) => !!v && typeof v === 'object' && 'notModified' in v;
      const agents304 = isEnv(agentsRes) && !!agentsRes.notModified && Array.isArray(prev?.agentsData);
      const terms304 = !partial && isEnv(termsRes) && !!termsRes.notModified && Array.isArray(prev?.terminalsData);
      const agentsBlanked = agents304 && !!prevAgentsEtag && agentsRes.etag === '';
      const termsBlanked = terms304 && !!prevTermsEtag && termsRes.etag === '';
      return {
        agents304,
        terms304,
        agentsBlanked,
        termsBlanked,
        partial,
        agentsEtag: agents304 ? (agentsBlanked ? '' : (agentsRes.etag || prevAgentsEtag)) : (isEnv(agentsRes) ? agentsRes.etag || '' : ''),
        terminalsEtag: partial ? '' : (terms304 ? (termsBlanked ? '' : (termsRes.etag || prevTermsEtag)) : (isEnv(termsRes) ? termsRes.etag || '' : '')),
        list: agents304 ? prev.agentsData : (isEnv(agentsRes) ? agentsRes.data : agentsRes),
        terminals: partial ? null : (terms304 ? prev.terminalsData : (isEnv(termsRes) ? termsRes.data : termsRes)),
      };
    }, (env) => {
      const clone = (v) => (typeof structuredClone === 'function' ? structuredClone(v) : JSON.parse(JSON.stringify(v)));
      env.agentsEtag = '';
      env.terminalsEtag = '';
      env.agents304 = false;
      env.terms304 = false;
      env.list = Array.isArray(env.list) ? clone(env.list) : env.list;
      env.terminals = Array.isArray(env.terminals) ? clone(env.terminals) : env.terminals;
      return [env.list, env.terminals];
    });
    if (!current()) return false;
    const curPrev = hostResults.get(hostID);
    const agentsInvalidated = envelope.agents304 && (envelope.agentsBlanked || (!!prevAgentsEtag && curPrev?.agentsEtag !== prevAgentsEtag));
    const termsInvalidated = envelope.terms304 && (envelope.termsBlanked || (!!prevTermsEtag && curPrev?.terminalsEtag !== prevTermsEtag));
    if (agentsInvalidated) envelope.agentsEtag = '';
    if (termsInvalidated) envelope.terminalsEtag = '';
    if (agentsInvalidated || termsInvalidated) {
      if (typeof pending !== 'undefined') { pending = true; pendingForceAll = true; }
    }
    const now = Date.now();
    if (!envelope.partial && envelope.agents304 && envelope.terms304 && prev?.status === 'ok') {
      if (agentsInvalidated || termsInvalidated) {
        if (curPrev) {
          if (agentsInvalidated) curPrev.agentsEtag = '';
          if (termsInvalidated) curPrev.terminalsEtag = '';
          curPrev.fetchedAt = 0;
        }
        return false;
      }
      prev.agentsEtag = envelope.agentsEtag;
      prev.terminalsEtag = envelope.terminalsEtag;
      prev.fetchedAt = now;
      return false;
    }
    const rawAgents = Array.isArray(envelope.list) ? envelope.list : [];
    const rawTerms = Array.isArray(envelope.terminals) ? envelope.terminals : [];
    const managed = keepUnread(rawAgents, hostID);
    const extra = unmanagedAgents(rawTerms, managed).map((a) => ({
      ...a, run: 'unmanaged:' + a.terminal, profile: a.name || a.engine, unmanaged: true,
    }));
    const extraTerms = extra.length ? new Set(extra.map((a) => a.terminal)) : null;
    const activeManaged = extraTerms ? managed.filter((a) => !extraTerms.has(a?.terminal)) : managed;
    const capped = capHostCards([...activeManaged, ...extra].map((a) => ({ ...a, hostID })));
    hostResults.set(hostID, {
      status: envelope.partial ? 'partial' : 'ok', name: entry.name, error: envelope.partial,
      agents: capped.agents, truncated: capped.dropped, total: activeManaged.length + extra.length,
      agentsEtag: envelope.agentsEtag, agentsData: rawAgents, terminalsEtag: envelope.terminalsEtag, terminalsData: envelope.partial ? null : rawTerms, fetchedAt: (agentsInvalidated || termsInvalidated) ? 0 : now,
    });
    return true;
  } catch (e) {
    ctl.abort();
    if (!current()) return false;
    const offline = e?.code === 'host_offline';
    const reason = e?.name === 'AbortError'
      ? `读取超时（${Math.round(HOST_TIMEOUT_MS / 1000)} 秒）`
      : e?.message || '读取失败';
    hostResults.set(hostID, { status: offline ? 'offline' : 'error', name: entry.name, error: reason, agents: [] });
    return true;
  } finally {
    clearTimeout(timer);
    signal?.removeEventListener('abort', onAbort);
  }
}

async function loadAllHosts(my, { forceAll = true, signal = null } = {}) {
  const entries = hostDirectory().list();
  const hostIDs = entries.map((e) => e.id);
  const active = activeHostID();
  const now = Date.now();
  let changed = false;
  // Offline hosts are known without a request: they keep a row with the
  // reason and never stop the others.
  for (const e of entries) {
    if (e.state !== 'offline') continue;
    const prev = hostResults.get(e.id);
    if (prev?.status !== 'offline' || prev?.name !== e.name) changed = true;
    hostResults.set(e.id, { status: 'offline', name: e.name, error: '主机离线，无法读取 Agent（在侧栏该宿主行恢复连接后重试）', agents: [] });
  }
  const online = entries.filter((e) => {
    if (e.state === 'offline') return false;
    if (forceAll || sameHostID(e.id, active)) return true;
    const prev = hostResults.get(e.id);
    return !prev || prev.status !== 'ok' || !Number.isFinite(prev.fetchedAt) || (now - prev.fetchedAt >= REMOTE_REFRESH_MS);
  });
  const hostChanged = await mapLimit(online, HOST_CONCURRENCY, (e) => loadOneHost(e, my, hostIDs, signal));
  if (hostChanged.some(Boolean)) changed = true;
  if (my !== seq) return false;
  // A host removed from the directory no longer belongs to this scope.
  for (const id of [...hostResults.keys()]) {
    if (!hostIDs.some((x) => sameHostID(x, id))) { hostResults.delete(id); changed = true; }
  }
  if (error) { error = ''; changed = true; }
  return changed;
}

function refreshHeader(ctx = null) {
  if (!summaryEl) return;
  if (boardMode()) {
    // The board's own host-scoped list (全部主机: every online host; current
    // host: its live list), so the count matches the lanes below.
    const list = ctx?.boardWs ?? boardWorkspaces(ctx);
    const lanes = groupWorkspaceLanes(list);
    morph(summaryEl, [
      h('span.ov-count', { key: 'board-total' }, `共 ${list.length} 个工作区`),
      ...lanes.filter((lane) => lane.workspaces.length).map((lane) => h('span.ov-count', { key: 'board:' + lane.key }, `${lane.label} ${lane.workspaces.length}`)),
    ]);
    morph(seenEl, []);
    stopAllBtn.hidden = true;
    return;
  }
  const c = attentionCounts(agents);
  morph(summaryEl, [
    h('span.ov-count.waiting', { key: 'waiting' }, `${c.waiting} 等你回答`),
    h('span.ov-count.error', { key: 'error' }, `${c.error} 出错`),
    c.stuck ? h('span.ov-count.stuck', { key: 'stuck' }, `卡住 ${c.stuck}`) : null,
    c.unread ? h('span.ov-count.unread', { key: 'unread' }, `做完未看 ${c.unread}`) : null,
    h('span.ov-count', { key: 'total' }, `共 ${agents.length} 个 Agent`),
    only ? h('button.btn.sm.ov-only', { key: 'only', type: 'button', title: '显示所有 Agent', onclick: () => { only = null; render(); } }, only === 'exited' ? '只看意外退出 · 显示全部' : '只看出错 · 显示全部') : null,
    away ? h('span.ov-away', { key: 'away' }, `离开后${KIND_TEXT[away.kind] || '有变化'}的`,
      h('button.ov-away-clear', { type: 'button', title: '显示所有 Agent', onclick: () => { away = null; render(); } }, '显示全部')) : null,
  ]);
  // FT51-02: the finished-unseen Agents of this list (filters included),
  // each through its own seen request; waiting and failed ones stay. Beside
  // the counts, which may be cut, so the button never is.
  morph(seenEl, c.unread ? [h('button.btn.sm.ov-seen', { key: 'seen-all', type: 'button', title: '把列表里做完未看的 Agent 都标为已看（等你回答和出错的不动）', onclick: () => markSeen(lastShown) }, '全部标为已看')] : []);
  // The batch picker reads the focused host's Agent list, so 全部主机 keeps
  // the per-card 「打断」 buttons (each writes to its own host) and hides the
  // header button instead of offering a list that is not the wall's.
  stopAllBtn.hidden = hostScope === HOST_SCOPE_ALL || !agents.some((a) => !a.unmanaged && a.state === 'working');
}
// OR-004: the state's one word (「离开后已完成的」「离开后等你回答的」).
const KIND_TEXT = { done: statusText('done'), error: statusText('error'), waiting: statusText('waiting') };

// Host + workspace is the identity: the same workspace id may exist on two
// hosts, and the focused host's live list and the others' catalogs are merged
// into one index per render.
let wsIndex = new Map();
function rebuildWsIndex() {
  wsIndex = new Map(knownWorkspaces().map((w) => [projectKey(w.hostID, w.id), w]));
}
const wsOf = (a) => wsIndex.get(projectKey(a?.hostID, a?.ws)) || null;

// The cards this opening can show: the away summary (FT5-01) and a grouped
// error/exit notice (FT47-03 / FT74-01) narrow the wall first; the filter
// chips then count only what is left, so their numbers match the cards.
function scopedCards() {
  const left = away ? agents.filter((a) => changedSince(a, away.since, away.kind)) : agents;
  return { left, picked: filterAgents(left, only) };
}

// What the filters read from one card; also what its text query searches.
// MR badges are the focused host's sidebar batch: another host's path must
// not borrow this host's MR (the same cwd can exist on both machines), so it
// stays unknown and matches no MR choice.
function filterArgs(ctx) {
  const activeHost = ctx ? ctx.activeHost : activeHostID();
  return {
    query,
    filters,
    fields: (a) => [...cardFields(a, wsOf(a)), hostScope === HOST_SCOPE_ALL ? hostNameFrom(ctx, a.hostID) : ''],
    mr: (a) => (sameHostID(a.hostID || activeHost, activeHost) ? mrSource?.info?.(a.cwd) || null : null),
    mrOn: !!mrSource?.available?.(),
  };
}

// paintFilters redraws the chips and their hit counts. Counts are faceted:
// each chip says what clicking it would show under the other conditions (see
// filterCounts). Unknown states/MRs belong to no chip.
function paintFilters(ctx) {
  if (!filtersEl) return;
  if (boardMode()) { paintBoardFilters(ctx); return; }
  const args = ctx.filterArgs;
  const { picked } = ctx.scoped;
  const counts = ctx.counts;
  const chip = (facet, key, label, n) => {
    const on = selected(facet, key);
    return h('button.ov-chip', {
      type: 'button', key: facet + ':' + key, 'aria-pressed': String(on),
      title: on ? `${label}：${n} 个 Agent（已选，点击取消）` : `${label}：${n} 个 Agent（点击只看这些）`,
      dataset: { facet, key, count: String(n) },
      onclick: () => toggleFacet(facet, key),
    }, label, h('span.ov-chip-n', String(n)));
  };
  const facet = (name, label, chips, title) => (chips.length
    ? h('div.ov-facet', { key: 'facet:' + name, role: 'group', 'aria-label': label, title },
      h('span.ov-facet-name', label), chips)
    : null);
  // Selected projects without cards right now keep their chip (count 0), so a
  // persisted choice can always be seen and switched off again. A project is
  // host + workspace; in 全部主机 the host name keeps equal workspace names
  // apart.
  const manyHosts = ctx.manyHosts;
  const projectLabel = (hostID, wsID) => {
    const ws = wsIndex.get(projectKey(hostID, wsID));
    const name = ws?.name || '未知工作区';
    return hostScope === HOST_SCOPE_ALL && manyHosts ? `${name} · ${hostNameFrom(ctx, hostID)}` : name;
  };
  const projectList = [...(picked || []), ...filters.projects.map(splitProjectKey).filter(Boolean).map((p) => ({ hostID: p.hostID, ws: p.wsID }))];
  const projects = projectOptions(projectList, projectLabel);
  const hostList = [...(picked || []), ...filters.hosts.map((id) => ({ hostID: id }))];
  const hosts = hostOptions(hostList, (id) => hostNameFrom(ctx, id));
  morph(filtersEl, [
    // One project has nothing to narrow; the group appears with the second or
    // while a project choice is active (so it can be switched off).
    facet('project', '项目', projects.length > 1 || filters.projects.length ? projects.map((p) => chip('project', p.id, p.label, counts.projects[p.id] || 0)) : [], '按工作区过滤（主机 + 工作区）'),
    // The host facet only exists where there is more than one host to choose.
    hostScope === HOST_SCOPE_ALL && (hosts.length > 1 || filters.hosts.length) ? facet('host', '主机', hosts.map((x) => chip('host', x.id, x.label, counts.hosts[x.id] || 0)), '按主机过滤') : null,
    facet('state', '状态', OVERVIEW_STATES.map((s) => chip('state', s.key, s.label, counts.states[s.key] || 0))),
    args.mrOn ? facet('mr', 'MR', MR_FILTERS.map((m) => chip('mr', m.key, m.label, counts.mrs[m.key] || 0)), 'MR 状态来自侧栏已有的 Codebase 徽标（当前主机可见的仓库）；其他主机与没读到的仓库是未知，不计入任何一项') : null,
    hasFilters(filters) || query ? h('button.ov-clear', { key: 'clear', type: 'button', title: '清除所有过滤条件（含搜索）', onclick: clearFilters }, icon('x'), '清除过滤') : null,
  ], { hold: 'press' });
}

function toggleBoardFacet(field, key) {
  const selected = boardFilters[field].includes(key);
  boardFilters = sanitizeWorkspaceBoardFilters({ ...boardFilters, [field]: selected ? boardFilters[field].filter((x) => x !== key) : [...boardFilters[field], key] });
  render();
}

function paintBoardFilters(ctx) {
  const all = ctx.boardWs;
  const counts = ctx.boardCounts;
  const chip = (field, facet, key, label, n) => {
    const on = boardFilters[field].includes(key);
    return h('button.ov-chip', {
      type: 'button', key: facet + ':' + key, 'aria-pressed': String(on),
      title: `${label}：${n} 个工作区（${on ? '已选，点击取消' : '点击只看这些'}）`,
      dataset: { facet, key, count: String(n) }, onclick: () => toggleBoardFacet(field, key),
    }, label, h('span.ov-chip-n', String(n)));
  };
  const hostChip = (id, label, n) => {
    const on = filters.hosts.includes(id);
    return h('button.ov-chip', {
      type: 'button', key: 'host:' + id, 'aria-pressed': String(on),
      title: `${label}：${n} 个工作区（${on ? '已选，点击取消' : '点击只看这些'}）`,
      dataset: { facet: 'host', key: id, count: String(n) }, onclick: () => toggleFacet('host', id),
    }, label, h('span.ov-chip-n', String(n)));
  };
  const ids = [...new Set([...all.map((ws) => ws.projectId || ''), ...boardFilters.projects])];
  const projectNames = ctx.boardProjectNames;
  const hosts = hostOptions(all.map((ws) => ({ hostID: ws.hostID || ctx.activeHost })), (id) => hostNameFrom(ctx, id));
  morph(filtersEl, [
    ids.length > 1 || boardFilters.projects.length ? h('div.ov-facet', { key: 'board-projects', role: 'group', 'aria-label': '按项目过滤工作区' },
      h('span.ov-facet-name', '项目'), ids.map((id) => chip('projects', 'project', id, projectNames.get(id) || '未知项目', counts.projects[id] || 0))) : null,
    hostScope === HOST_SCOPE_ALL && (hosts.length > 1 || filters.hosts.length)
      ? h('div.ov-facet', { key: 'board-hosts', role: 'group', 'aria-label': '按主机过滤工作区' },
        h('span.ov-facet-name', '主机'),
        hosts.map((x) => hostChip(x.id, x.label, counts.hosts[String(x.id || '').toLowerCase()] || 0)))
      : null,
    h('div.ov-facet', { key: 'board-statuses', role: 'group', 'aria-label': '按人工状态过滤工作区' },
      h('span.ov-facet-name', '人工状态'), WORKSPACE_STATUSES.map((s) => chip('statuses', 'workspace-status', s.key, s.label, counts.statuses[s.key] || 0))),
    hasWorkspaceBoardFilters(boardFilters) || filters.hosts.length || query ? h('button.ov-clear', { key: 'clear', type: 'button', title: '清除所有过滤条件（含搜索）', onclick: clearFilters }, icon('x'), '清除过滤') : null,
  ], { hold: 'press' });
}

// The wall is rebuilt from data and morphed onto the current one: cards keep
// their nodes (focus, :hover, scroll stay), and while the pointer rests on a
// card nothing is put in front of it until it leaves (util.js morph).
function render() {
  if (!visible()) return;
  count('render.overview');
  const board = boardMode();
  viewAgentsBtn.setAttribute('aria-pressed', String(!board));
  viewBoardBtn.setAttribute('aria-pressed', String(board));
  sortEl.hidden = board;
  seenEl.hidden = board;
  filterEl.placeholder = board ? '筛选工作区、项目或路径' : '筛选（直接打字）';
  filterEl.setAttribute('aria-label', board ? '筛选工作区、项目或路径' : '筛选 Agent：标题、工作区、上下文或当前动作');
  // An unchanged redraw must write nothing (the clock text is the only
  // exception): assigning the same dataset value still records a mutation.
  if (bodyEl.dataset.mode !== viewMode) bodyEl.dataset.mode = viewMode;
  const hostEntries = hostDirectory().list();
  const hostNameMap = new Map();
  for (const e of hostEntries) {
    const k = normHostID(e.id);
    if (!hostNameMap.has(k)) hostNameMap.set(k, e.name);
  }
  const ctx = {
    hostEntries,
    manyHosts: hostEntries.length > 1,
    activeHost: activeHostID(),
    hostNameMap,
  };
  if (!board) {
    const wsList = knownWorkspaces(ctx);
    wsIndex = new Map(wsList.map((w) => [projectKey(w.hostID, w.id), w]));
    ctx.wsList = wsList;
    const prevCards = new Map();
    for (const c of bodyEl.querySelectorAll('.ov-card')) {
      if (!c.closest('[inert]')) prevCards.set(agentKey({ hostID: c.dataset.host, run: c.dataset.run }), c);
    }
    ctx.prevCards = prevCards;
    ctx.scoped = scopedCards();
    ctx.filterArgs = filterArgs(ctx);
    const { shown, counts } = filterAndCountCards(ctx.scoped.picked, ctx.filterArgs);
    ctx.shown = shown;
    ctx.counts = counts;
  } else {
    ctx.projectNameMaps = new Map();
    const boardWs = boardWorkspaces(ctx);
    const boardProjectNames = new Map();
    for (const ws of boardWs) {
      const id = ws.projectId || '';
      if (!boardProjectNames.has(id)) boardProjectNames.set(id, boardProjectNameFrom(ctx, ws.hostID || ctx.activeHost, ws.projectId));
    }
    const prevBoardCards = new Map();
    for (const c of bodyEl.querySelectorAll('.ov-ws-card')) {
      if (!c.closest('[inert]')) prevBoardCards.set(projectKey(c.dataset.host, c.dataset.ws), c);
    }
    const { shown: boardShown, counts: boardCounts } = filterAndCountWorkspaces(boardWs, {
      query,
      ...boardFilters,
      projectName: (id) => boardProjectNames.get(id) || '未知项目',
      hostOf: (ws) => normHostID(ws.hostID || ctx.activeHost),
      hosts: filters.hosts,
    });
    ctx.boardWs = boardWs;
    ctx.boardProjectNames = boardProjectNames;
    ctx.prevBoardCards = prevBoardCards;
    ctx.boardShown = boardShown;
    ctx.boardCounts = boardCounts;
  }
  // 「打断」 is removed once the Agent stops; morph removes the focused node
  // itself, so remember its card (host + run) and hand focus back after the
  // redraw. A bare run is not enough: another host may have the same one.
  const focusedStop = document.activeElement?.closest?.('.ov-stop');
  const stopCard = focusedStop && bodyEl.contains(focusedStop)
    ? focusedStop.closest('.ov-cell')?.querySelector('.ov-card') : null;
  const stopKey = stopCard ? { run: stopCard.dataset.run || '', host: stopCard.dataset.host || '' } : null;
  lastShown = [];
  const nextWall = wall(ctx);
  refreshHeader(ctx);
  paintFilters(ctx);
  morph(bodyEl, nextWall, { hold: 'hover' });
  syncClock();
  if (stopKey) {
    const card = bodyEl.querySelector(`.ov-card[data-run="${CSS.escape(stopKey.run)}"][data-host="${CSS.escape(stopKey.host)}"]`);
    const cell = card?.parentElement;
    (cell?.querySelector('.ov-stop') || cell?.querySelector('.ov-card'))?.focus({ preventScroll: true });
  }
  // The wall morphs in place, so focus and hover keep their own nodes; only
  // the EX1-03 status-bar landing focuses a card once it is drawn (the first
  // async read may land after openOverview already rendered). The landing run
  // is the focused host's: 全部主机 may hold the same run on another host.
  const land = landing && bodyEl.querySelector(`.ov-card[data-run="${CSS.escape(landing)}"][data-host="${CSS.escape(ctx.activeHost)}"]`);
  if (land) { landing = null; land.focus(); land.scrollIntoView({ block: 'nearest' }); }
}

// OVF-ALL: a host that is offline, failed or was cut short gets its own row
// above the wall. Its cards are missing, every other host keeps its data, and
// the reason is stated instead of a silent gap.
function hostProblemRows(ctx) {
  if (hostScope !== HOST_SCOPE_ALL) return [];
  return (ctx ? ctx.hostEntries : hostDirectory().list()).map((e) => {
    const r = hostResults.get(e.id);
    if (!r) return null;
    if (r.status === 'ok' && !r.truncated) return null;
    let reason = '';
    if (r.status === 'offline') reason = r.error || '主机离线，无法读取 Agent';
    else if (r.status === 'partial') reason = `部分读取失败：${r.error}`;
    else if (r.status === 'error') reason = r.error || '读取 Agent 列表失败';
    if (r.truncated) {
      const total = Number.isFinite(r.total) ? r.total : (r.agents?.length || 0) + r.truncated;
      reason = [reason, `只显示前 ${HOST_RESULT_LIMIT} 个 Agent（共 ${total} 个）`].filter(Boolean).join('；');
    }
    const tone = r.status === 'offline' ? '.offline' : r.status === 'partial' || r.truncated ? '.partial' : '.failed';
    return h('div.ov-host-row' + tone, { key: 'host-row:' + e.id, dataset: { host: e.id, status: r.status } },
      h('span.ov-host-name', e.name), h('span.ov-host-reason', reason),
      h('button.ov-host-retry', { type: 'button', title: `重新读取 ${e.name}`, onclick: () => load() }, '重试'));
  }).filter(Boolean);
}

function wall(ctx) {
  const problems = hostProblemRows(ctx);
  const problemBlock = problems.length ? h('div.ov-hosts', { key: 'host-rows', 'aria-label': '主机状态' }, problems) : null;
  // The board shows the same host rows: an offline host's workspaces are not
  // in the lanes, its reason is stated once above them.
  if (boardMode()) return [problemBlock, boardWall(ctx)].filter(Boolean);
  if (error) return h('div.ov-empty', icon('warn'), h('h3', '读取 Agent 列表失败'), h('p', error));
  if (!agents.length) {
    if (!loaded) return problemBlock ? [problemBlock] : [];
    if (!problemBlock) return emptyWall();
    return [problemBlock, h('div.ov-empty', { key: 'host-empty' }, icon('agents'), h('h3', '没有可显示的 Agent'),
      h('p', '读到的主机没有 Agent；读不到的主机见上面一行。'))];
  }
  const { left, picked } = ctx.scoped;
  if (!left.length) {
    return [problemBlock, h('div.ov-empty', { key: 'away-empty' }, icon('agents'), h('h3', '没有符合的 Agent'),
      h('p', '这些 Agent 回来后又换了状态。点「显示全部」看所有 Agent。'))].filter(Boolean);
  }
  // FT47-03 / FT74-01: opened from a grouped notice, only its Agents.
  if (!picked.length) {
    return [problemBlock, h('div.ov-empty', { key: 'only-empty' }, icon('agents'), h('h3', only === 'exited' ? '现在没有意外退出的 Agent' : '现在没有出错的 Agent'), h('p', '它们可能已经恢复，点「显示全部」看所有 Agent。'))].filter(Boolean);
  }
  // OVF: the structured chips and the text query narrow the same list; a
  // grouped-notice or away scope applies first.
  const shown = ctx.shown;
  lastShown = shown;
  if (!shown.length) return [problemBlock, emptyFiltered()].filter(Boolean);
  // Attention keeps the workspace groups; a usage sort is one flat list so
  // the biggest comes first across workspaces (each card names its own).
  // Groups are host-scoped: equal workspace ids on two hosts are two groups.
  const manyHosts = ctx.manyHosts;
  const groupName = (g) => {
    const wsName = g.ws?.name || '未知工作区';
    return hostScope === HOST_SCOPE_ALL && manyHosts ? `${wsName} · ${hostNameFrom(ctx, g.hostID)}` : wsName;
  };
  const groups = sortBy === 'attention'
    ? groupByWorkspace(shown, ctx.wsList).map((g) => ({ ...g, key: 'group:' + g.key, name: groupName(g) }))
    : [{ agents: sortCards(shown, sortBy), key: 'sort:' + sortBy, name: SORTS.find((x) => x.key === sortBy).label, hostID: '', ...attentionCounts(shown) }];
  let n = 0;
  return [problemBlock, ...groups.map((group) => {
    const counts = [`${group.agents.length} 个 Agent`];
    if (group.waiting) counts.push(`${group.waiting} 等你回答`);
    if (group.error) counts.push(`${group.error} 出错`);
    return h('div.ov-group', { key: group.key },
      h('div.ov-ws', h('span.ov-ws-name', group.name), workspaceStatusMark(group.ws), h('span.ov-ws-count', counts.join(' · ')), h('span.fill'),
        // WN: the workspace-scoped entry (notes and links); the group header
        // is the workspace's own row on the wall. It reads and writes the
        // focused host's workspace, so another host's group has no entry.
        group.ws && sameHostID(group.hostID, ctx.activeHost) ? h('button.ov-ws-detail', { type: 'button', title: '工作区详情：备注与需求/MR/文档链接', 'aria-label': `${group.name}：工作区详情`,
          onclick: (e) => { openWorkspaceDetails(group.ws, { anchor: e.currentTarget }); } }, icon('file'), '详情') : null),
      h('div.ov-grid', { 'aria-label': `${group.name} 的 Agent` },
        ...group.agents.map((a) => card(a, wsOf(a), ++n, ctx))));
  })].filter(Boolean);
}

function boardWall(ctx) {
  const all = ctx.boardWs;
  if (!all.length) {
    return h('div.ov-empty', icon('agents'), h('h3', '还没有工作区'),
      h('p', hostScope === HOST_SCOPE_ALL ? '读到的主机还没有工作区；读不到的主机见上面一行。' : '先在侧栏创建项目与工作区，再按需要设置人工状态。'));
  }
  const shown = ctx.boardShown;
  if (!shown.length) return h('div.ov-empty', icon('search'), h('h3', '没有符合过滤条件的工作区'),
    h('p', '人工状态与主机过滤只读取用户显式设置，不会按 Agent 状态猜测。'),
    h('button.btn.sm', { type: 'button', onclick: clearFilters }, icon('x'), '清除过滤'));
  const agentsByWs = new Map();
  const curHost = ctx.activeHost;
  for (const a of agents) {
    const k = `${a.hostID || curHost}\0${a.ws}`;
    let bucket = agentsByWs.get(k);
    if (!bucket) { bucket = []; agentsByWs.set(k, bucket); }
    bucket.push(a);
  }
  const boardCtx = {
    ctx,
    agentsByWs,
    manyHosts: hostScope === HOST_SCOPE_ALL && ctx.manyHosts,
  };
  return h('div.ov-board', { 'aria-label': '工作区人工状态看板' }, groupWorkspaceLanes(shown).map((lane) => boardLane(lane, all, boardCtx)));
}

function clearDropMarks() {
  for (const el of bodyEl.querySelectorAll('[data-drop-target]')) el.removeAttribute('data-drop-target');
  for (const el of bodyEl.querySelectorAll('[data-dragging]')) el.removeAttribute('data-dragging');
}

function boardLane(lane, workspaces, boardCtx) {
  return h('section.ov-lane', {
    key: 'lane:' + lane.key, dataset: { status: lane.key }, 'aria-label': `${lane.label}，${lane.workspaces.length} 个工作区`,
    ondragover: (e) => {
      if (!hasWorkspaceDrag(e.dataTransfer)) return;
      e.preventDefault();
      e.dataTransfer.dropEffect = 'move';
      e.currentTarget.dataset.dropTarget = 'true';
    },
    ondragleave: (e) => { if (!e.currentTarget.contains(e.relatedTarget)) e.currentTarget.removeAttribute('data-drop-target'); },
    ondrop: (e) => {
      if (!hasWorkspaceDrag(e.dataTransfer)) return;
      e.preventDefault();
      const id = readWorkspaceDrag(e.dataTransfer);
      const hostID = readWorkspaceDragHost(e.dataTransfer);
      // The dragged workspace is host + id: the same id may exist on two hosts.
      const plan = workspaceDropPlan(workspaces, id, lane.key, hostID);
      const ws = plan ? workspaces.find((item) => item.id === plan.id && (!hostID || sameHostID(wsHostOf(item), hostID))) : null;
      clearDropMarks();
      if (plan && ws) void setWorkspaceStatus(ws, plan.status, wsHostOf(ws));
    },
  },
    h('div.ov-lane-head', h('span.ov-lane-dot', { 'aria-hidden': 'true' }), h('h3', lane.label), h('span.ov-lane-count', String(lane.workspaces.length)),
      h('button.icon-btn.ov-lane-add', { type: 'button', title: laneAddTitle(lane.label), 'aria-label': laneAddTitle(lane.label), dataset: { status: lane.key },
        onclick: () => { void newWorkspace(laneAddProject(boardFilters, app.ws?.projectId), { status: lane.key, stay: true }); } }, icon('plus'))),
    h('div.ov-lane-cards', { role: 'list', 'aria-label': `${lane.label}工作区` },
      lane.workspaces.length ? lane.workspaces.map((ws) => boardCard(ws, boardCtx)) : h('p.ov-lane-empty', '拖工作区到这里，或用卡片上的人工状态下拉。')));
}

function boardAgentText(list) {
  if (!list.length) return '暂无 Agent';
  const c = attentionCounts(list), working = list.filter((a) => stateBucket(a) === 'working').length;
  const parts = [`${list.length} 个 Agent`];
  if (working) parts.push(`${working} 运行中`);
  if (c.waiting) parts.push(`${c.waiting} 等你回答`);
  if (c.error) parts.push(`${c.error} 出错`);
  if (!working && !c.waiting && !c.error && list.every((a) => stateBucket(a) === 'done')) parts.push('已完成');
  return parts.join(' · ');
}

function boardCard(ws, boardCtx) {
  const ctx = boardCtx.ctx;
  const hostID = ws.hostID || ctx.activeHost;
  // Host + workspace: another host's Agent with the same workspace id is not
  // this card's Agent.
  const mine = boardCtx?.agentsByWs?.get(`${hostID}\0${ws.id}`) || [];
  const agentText = boardAgentText(mine);
  const project = boardProjectNameFrom(ctx, hostID, ws.projectId);
  const projectLabel = boardCtx?.manyHosts ? `${project} · ${hostNameFrom(ctx, hostID)}` : project;
  const isActiveHost = sameHostID(hostID, ctx.activeHost);
  // MR badges are the focused host's sidebar batch; another host's roots stay
  // unknown (a same path may exist on both machines).
  const mrInfos = mrSource?.available?.() && isActiveHost
    ? (ws.roots || []).map((r) => mrSource.info?.(r.path)).filter(Boolean) : [];
  const hint = workspaceCompletionHint(ws, mine, mrInfos);
  const menu = (x, y) => contextMenu(x, y, [
    { header: ws.name },
    { label: '打开工作区', icon: 'terminal', onClick: () => chooseWorkspace(ws) },
    // The details popover reads and writes the focused host's workspace, so
    // another host's card does not offer it; its manual status is host-scoped.
    ...(isActiveHost ? [{ label: '工作区详情…', icon: 'file', onClick: () => openWorkspaceDetails(ws, { x, y }) }] : []),
    '-',
    ...workspaceStatusItems(ws, hostID),
  ], { label: `${ws.name} 工作区菜单` });
  const sig = JSON.stringify([ws.name || '', projectLabel, agentText, hint || '', ws.status || '', isActiveHost]);
  const cardEl = memoChildren(h('article.ov-ws-card', {
    key: 'workspace:' + projectKey(hostID, ws.id), tabindex: '0', draggable: 'true', role: 'listitem',
    dataset: { ws: ws.id, host: hostID, status: ws.status || '' },
    'aria-label': `${ws.name}，${projectLabel}，人工状态 ${workspaceStatusLabel(ws.status)}，Agent ${agentText}${hint ? '，' + hint : ''}`,
    oncontextmenu: (e) => { if (e.target.closest('select')) return; e.preventDefault(); menu(e.clientX, e.clientY); },
    onkeydown: (e) => {
      if (e.target !== e.currentTarget) return;
      if (e.key === 'Enter') { e.preventDefault(); chooseWorkspace(ws); }
      else if (e.key === 'ContextMenu' || (e.key === 'F10' && e.shiftKey)) {
        e.preventDefault();
        const r = e.currentTarget.getBoundingClientRect(); menu(r.left + 12, r.top + 24);
      }
    },
    ondragstart: (e) => {
      if (e.target.closest('button, select, input, a')) { e.preventDefault(); return; }
      if (!writeWorkspaceDrag(e.dataTransfer, ws.id, hostID)) { e.preventDefault(); return; }
      e.currentTarget.dataset.dragging = 'true';
    },
    ondragend: clearDropMarks,
  }), ctx.prevBoardCards.get(projectKey(hostID, ws.id)), sig, () => {
    const status = h('select.ov-ws-status', {
      'aria-label': `${ws.name}：人工状态`, title: '人工状态（键盘可改；不会随 Agent / MR 自动改变）', value: ws.status || '',
      onchange: (e) => { const x = e.currentTarget.closest('.ov-ws-card')?._x; if (x) void setWorkspaceStatus(x.ws, e.currentTarget.value, x.hostID); },
    }, ...WORKSPACE_STATUSES.map((s) => h('option', { value: s.key }, s.label)));
    status.value = ws.status || '';
    return [
      h('div.ov-ws-card-top', h('button.ov-ws-open', { type: 'button', title: `打开工作区「${ws.name}」`, onclick: (e) => { const x = e.currentTarget.closest('.ov-ws-card')?._x; if (x) chooseWorkspace(x.ws); } }, ws.name),
        h('button.icon-btn.ov-ws-more', { type: 'button', title: '工作区操作', 'aria-label': `${ws.name}：工作区操作`, 'aria-haspopup': 'menu', onclick: (e) => { const x = e.currentTarget.closest('.ov-ws-card')?._x; if (!x) return; const r = e.currentTarget.getBoundingClientRect(); x.menu(r.left, r.bottom); } }, icon('more'))),
      h('div.ov-ws-project', projectLabel),
      h('div.ov-ws-agent', h('span.ov-ws-agent-label', 'Agent'), agentText),
      hint ? h('div.ov-ws-hint', hint) : null,
      h('div.ov-ws-actions', status,
        isActiveHost ? h('button.btn.sm', { type: 'button', onclick: (e) => { const x = e.currentTarget.closest('.ov-ws-card')?._x; if (x) openWorkspaceDetails(x.ws, { anchor: e.currentTarget }); } }, icon('file'), '详情') : null),
    ];
  });
  cardEl._x = { ws, hostID, menu };
  return cardEl;
}

async function chooseWorkspace(ws) {
  if (!pickWorkspaceFn) return;
  try { if (await pickWorkspaceFn(ws)) closeOverview({ restore: false }); }
  catch { /* the page reports the navigation error */ }
}

function emptyFiltered() {
  const structured = hasFilters(filters);
  const clear = h('button.btn.sm', { type: 'button', onclick: clearFilters }, icon('x'), '清除过滤');
  if (query) {
    return h('div.ov-empty', icon('search'), h('h3', `没有匹配「${query}」的 Agent`),
      h('p', structured ? '搜索和项目/主机/状态/MR 过滤叠加后没有命中。' : '按 Esc 清除筛选。'), clear);
  }
  return h('div.ov-empty', icon('search'), h('h3', '没有符合过滤条件的 Agent'),
    h('p', '当前的项目、主机、状态或 MR 过滤没有命中任何卡片。'), clear);
}

// FT32-05: the empty wall launches straight into the ＋ Agent menu of the
// current context; without one the button says why it cannot.
function emptyWall() {
  const ctx = !!app.ui?.ctx;
  return h('div.ov-empty', icon('agents'), h('h3', '还没有 Agent'),
    h('p', '在任一工作区里新建 Agent 后，这里会汇总所有工作区里等你回答或出错的 Agent。'),
    h('button.btn.primary', {
      type: 'button', disabled: !ctx, 'aria-describedby': ctx ? undefined : 'ov-new-why',
      onclick: (e) => { launching = true; openAddMenu(e.currentTarget, { agentsOnly: true }); },
    }, icon('agents'), '新 Agent…'),
    ctx ? null : h('p.ov-why#ov-new-why', '当前没有打开的工作区：先在侧栏选一个工作区。'));
}

function cardText(a, ws) {
  const ctx = ws && a.context ? contextLabel(ws, a.context) : null;
  const ctxLabel = ctx ? `${ctx.name}${ctx.sub ? ' · ' + ctx.sub : ''}` : '';
  return { title: a.title || cliLabel(a.profile), wsName: ws?.name || '未知工作区', ctxLabel };
}
function cardFields(a, ws) {
  const t = cardText(a, ws);
  return [t.title, t.wsName, t.ctxLabel, a.activity];
}

function card(a, ws, n, ctx) {
  const { title, wsName, ctxLabel } = cardText(a, ws);
  // In 全部主机 the host name is part of where the card is: the same workspace
  // name and run id can exist on two machines.
  const hostLabel = hostScope === HOST_SCOPE_ALL && ctx.manyHosts ? hostNameFrom(ctx, a.hostID) : '';
  const where = [hostLabel, wsName, ctxLabel].filter(Boolean).join(' · ');
  const members = Array.isArray(a.members) ? a.members.length : Number(a.members) || 0;
  const asking = a.state === 'waiting' && !!a.ask;
  // 「打断」 sits beside the card button (a button cannot hold another one).
  const stop = !a.unmanaged && a.state === 'working' ? h('button.ov-stop', { type: 'button', title: '向这个 Agent 发送 Esc，停下正在运行的这一轮',
    'aria-label': `打断「${title}」`, onclick: () => interruptAgent(a) }, icon('stop'), '打断') : null;
  const displayStatus = agentDisplayStatus(a);
  const stateClass = (displayStatus === 'waiting' || displayStatus === 'error' || displayStatus === 'working')
    ? displayStatus
    : (a.state || 'done');
  const stateText = displayStatus !== uiStatus(a) ? agentDisplayText(a) : stateLabel(a);
  const activityText = a.activity && !(asking && a.activity === a.ask.text) ? a.activity : '';
  const askRisk = asking ? (askRiskClass(a.ask) || '') : '';
  const askText = asking ? (a.ask.text || '问题内容见终端') : '';
  const askAt = asking ? (a.ask.at || '') : '';
  const endsAskingText = endsWithQuestion(a) ? a.endsAsking : '';
  const wakeupLine = wakeupOf(a) && !a.wakeup.overdue ? wakeupText(a) : '';
  const continueLine = a.terminalContinue ? terminalContinueText(a.terminalContinue) : '';
  const used = usageLine(a.usage);
  const time = cardClock(a);
  const shortcut = n <= 9 ? n : 0;
  const prevCard = ctx.prevCards.get(agentKey(a));
  const sig = JSON.stringify([a.profile || '', title, stateClass, stateText, shortcut, where, activityText, asking ? [askRisk, askText, askAt] : null, endsAskingText, wakeupLine, continueLine, Boolean(time), used, !!a.unmanaged, members]);
  if (time && prevCard?._childrenSignature === sig) {
    const prevClock = prevCard._clockEl || prevCard.querySelector('[data-clock]');
    if (prevClock) {
      prevCard._clockEl = prevClock;
      if (prevClock.textContent !== time.text) prevClock.textContent = time.text;
    }
  }
  const el = memoChildren(h('button.ov-card', {
    type: 'button', dataset: { state: stateClass, attention: String(a.attention || 0), run: a.run, host: a.hostID || '', ...(time?.stuck ? { stuck: '' } : {}) },
    title: `${title}\n${where}${a.cwd ? '\n' + a.cwd : ''}\n点击切到这个 Agent 的终端`,
    'aria-keyshortcuts': shortcut ? String(shortcut) : undefined,
    onclick: () => choose(a),
    oncontextmenu: (e) => { e.preventDefault(); cardMenu(e.clientX, e.clientY, a, ws, title); },
  }), prevCard, sig, () => {
    const clockEl = time ? h('div.ov-clock', { key: 'clock', dataset: { clock: '' } }, time.text) : null;
    // The tick gets the node on the page: a kept card keeps its own nodes.
    // Read the latest agent from the card's `_x` (which morph updates before
    // the memoized-children short-circuit) so memoized clock nodes never go stale.
    if (clockEl) {
      clockEl._x = {
        tick: (now, node) => {
          const cardEl = node._card || node.closest('.ov-card');
          const latest = cardEl?._x?.agent;
          if (!latest) return;
          const next = cardClock(latest, now), text = next?.text || '';
          if (node.textContent !== text) node.textContent = text;
          cardEl.toggleAttribute('data-stuck', !!next?.stuck);
        },
      };
    }
    return [
      h('div.ov-card-top', cliLogo(a.profile),
        h('span.ov-card-title', title),
        h('span.ov-state.' + stateClass, h('i'), stateText),
        shortcut ? h('span.ov-key', { 'aria-hidden': 'true' }, String(shortcut)) : null),
      h('div.ov-where', where),
      activityText ? h('div.ov-now', activityText) : null,
      asking ? h('div.ov-ask' + (askRisk ? '.' + askRisk : ''), askText) : null,
      // FT79-01 / FT99-02: the closing question, or when it continues by itself.
      endsAskingText ? h('div.ov-ask', endsAskingText) : null,
      wakeupLine ? h('div.ov-now', wakeupLine) : null,
      continueLine ? h('div.ov-now', continueLine) : null,
      clockEl,
      asking ? timeTag(askAt, { cls: '.ov-ask-when', kind: 'wait' }) : null,
      used ? h('div.ov-usage', used) : null,
      h('div.ov-card-foot', h('span', cliLabel(a.profile)), a.unmanaged ? h('span', '未托管') : null, members ? h('span', `${members} 个成员`) : null,
        h('span.ov-open', '打开终端', icon('chevron'))),
    ];
  });
  // e/w/s/u read the kind at key press: stuck and unseen change with time alone.
  el._x = { agent: a, menu: (x, y) => cardMenu(x, y, a, ws, title) };
  // The grid's direct child is the cell; its key keeps the card node (and so
  // focus, hover and the clock tick) with the Agent while 「打断」 comes and
  // goes. The key is host + run: two hosts may return the same run id.
  return h(stop ? 'div.ov-cell.can-stop' : 'div.ov-cell', { key: 'agent:' + agentKey(a) }, el, stop,
    a.unmanaged ? terminalContinueChip(a.terminal, a.terminalContinue, a.hostID) : null);
}

// FT36-03: 「精简重开…」 waits for FT36-02's handoff-only fork; until then
// the menu has 打开 and the sidebar's 关闭终端 (same confirm and close path).
function cardMenu(x, y, a, ws, title) {
  contextMenu(x, y, [
    { header: title },
    { label: '打开', icon: 'terminal', onClick: () => choose(a) },
    !a.unmanaged && interruptItem(a),
    '-',
    // WN: the workspace this card belongs to; its notes and links sit here.
    // They are the focused host's, so another host's card does not offer them.
    // 人工状态 is host-scoped, so it is offered for every card.
    ...(ws ? [
      ...(sameHostID(a.hostID, activeHostID()) ? [{ label: '工作区详情…', icon: 'file', onClick: () => openWorkspaceDetails(ws, { x, y }) }, '-'] : []),
      ...workspaceStatusItems(ws, ws.hostID || a.hostID),
      '-',
    ] : []),
    { label: '关闭终端', icon: 'x', danger: true, onClick: () => closeAgentTerminal({ ...ws, id: a.ws, hostID: a.hostID }, { terminalId: a.terminal, managed: !a.unmanaged, run: a.unmanaged ? undefined : a.run, agent: a.unmanaged ? undefined : a }, title) },
  ].filter(Boolean), { label: `${title} 菜单` });
}

// A card may belong to another host (全部主机). The pick callback moves the
// page to that host first and then opens its Agent; the wall no longer refuses
// the click here against the focused host's identity.
async function choose(a) {
  if (!pickFn) return;
  try {
    if (await pickFn(a)) closeOverview({ restore: false });
  } catch { /* the page reports a toast; the wall stays usable */ }
}
