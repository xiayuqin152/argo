// 跨 Agent 全局活动时间线面板（feat/activity-timeline）。按需打开：打开
// 时才请求 GET /api/activity，关闭即清空数据并中止在途请求，不做常驻轮询。
// 纯规则（排序、合并、过滤、分页、点回解析）在 activity-timeline-model.js。
//
// 入口：命令面板「活动时间线」与侧栏全局导航；点回会话走注入的 openAgent
// （与总览卡片同一条路），点回文件先切到该工作区再开只读文件标签。
import { h, icon, bus, timeTag, debounce, asset, ensureStylesheet } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { app } from './state.js';
import { contextOf, contextExists, rootKey } from './contexts.js';
import { modal, toast, registerDialog, menuOpen } from './ui.js';
import { isImeOwned, createImeGuard, bindImeGuard } from './ime.js';
import { focusableElements, captureFocusTarget, restoreFocus } from './focus.js';
import { beginNavigation } from './navigation.js';
import { openFileView } from './file-view.js';
import {
  EVENT_TYPES, TYPE_LABEL, timeWindow, mergeEvents, filterEvents, pageOf,
  buildQuery, resolveTarget, agentOptions, workspaceOptions,
  localDateString, dayStep, historyAllowed, historyStatus, historyNoticeText,
  historyOpenSpec, collapseNoise, noiseSummary,
} from './activity-timeline-model.js';

const PAGE_SIZE = 200; // 一次渲染的最大行数，超出本地分页，避免长列表卡顿
let overlay = null, headEl = null, listEl = null, moreLocalBtn = null, moreRemoteBtn = null, summaryEl = null;
let wsSelEl = null, runSelEl = null, customEl = null, clearBtn = null;
let dayEl = null, dayInputEl = null, historyToggleEl = null, historyLabelEl = null, scopeEl = null;
let searchEl = null, searchIme = null, onSearchDebounced = null, searchJustEndedComposing = false;
const chipEls = new Map();
const expandedNoise = new Set(); // 被用户展开的连接生命周期噪声组 key
let open = false, loading = false, loadSeq = 0, abortCtl = null, dialog = null;
let openTargetSeq = 0, sourcesSeq = 0, sourcesAbortCtl = null, sourcesInFlight = false;
let prevEl = null, prevTarget = null;
let items = [], itemsHostID = ''; // 已加载页合并去重后的升序事件
let nextCursor = '', pageQuery = null;
let shown = PAGE_SIZE; // 本地已展开的渲染窗口
let openAgentFn = null, switchWorkspaceFn = null, hostBound = false;
let resultHistory = historyStatus(false, null); // 最近一次成功响应是否含历史会话及部分状态

let lastSources = null, lastSourcesHost = '';
let syncedWsItems = null, syncedWsIds = new Set();
let syncedAgentsItems = null, cachedAgents = [];
let syncedRunItems = null, syncedRunWs = '', syncedRunIds = new Set();
let cachedFilteredItems = null, cachedFilterSig = '', cachedFiltered = [];
let renderedItemsRef = null, renderedFilterSig = '', renderedWorkspacesRef = null, renderedCount = 0;
let renderedEntrySigs = [];

function resetCaches() {
  pageQuery = null;
  itemsHostID = '';
  resultHistory = historyStatus(false, null);
  expandedNoise.clear();
  lastSources = null;
  lastSourcesHost = '';
  syncedWsItems = null;
  syncedWsIds = new Set();
  syncedAgentsItems = null;
  cachedAgents = [];
  syncedRunItems = null;
  syncedRunWs = '';
  syncedRunIds = new Set();
  cachedFilteredItems = null;
  cachedFilterSig = '';
  cachedFiltered = [];
  renderedItemsRef = null;
  renderedFilterSig = '';
  renderedWorkspacesRef = null;
  renderedCount = 0;
  renderedEntrySigs = [];
}

// 面板自己的过滤状态；每次改动都重新请求（服务端过滤+分页是权威结果）。
const state = {
  preset: '2h', customFrom: '', customTo: '', day: localDateString(new Date()),
  ws: '', run: '', types: new Set(), q: '', history: false,
};

const effectiveHistory = () => state.history && historyAllowed(state.types);

async function load() {
  const seq = ++loadSeq;
  abortCtl?.abort();
  const ctl = new AbortController();
  abortCtl = ctl;
  loading = true;
  renderChrome();
  const win = timeWindow(state.preset, new Date(), { from: state.customFrom, to: state.customTo, day: state.day });
  if (!win.from) {
    items = []; nextCursor = ''; loading = false;
    resultHistory = historyStatus(false, null);
    expandedNoise.clear();
    if (abortCtl === ctl) abortCtl = null;
    if (open) render();
    return;
  }
  const hostID = activeHostID();
  // 服务端包含 to。自然日的右边界取次日零点前的最后一纳秒。
  const to = state.preset === 'day'
    ? new Date(Date.parse(win.to) - 1).toISOString().replace('.999Z', '.999999999Z')
    : win.to;
  const query = buildQuery({
    from: win.from, to, ws: state.ws, run: state.run,
    types: [...state.types], q: state.q, limit: 500, history: effectiveHistory(),
  });
  try {
    const res = await apiFor(hostID).activity(query, { signal: ctl.signal });
    if (seq !== loadSeq || !open || hostID !== activeHostID()) return; // 一次更新的请求作废
    if (res.sources) {
      lastSources = res.sources;
      lastSourcesHost = hostID;
    }
    pageQuery = query;
    items = mergeEvents([res]);
    itemsHostID = hostID;
    nextCursor = res.nextCursor || '';
    shown = PAGE_SIZE;
    expandedNoise.clear();
    resultHistory = historyStatus(!!query.history, res.history);
  } catch (e) {
    if (seq !== loadSeq || !open || hostID !== activeHostID() || e?.name === 'AbortError') return;
    items = []; itemsHostID = ''; nextCursor = '';
    resultHistory = historyStatus(false, null);
    expandedNoise.clear();
    toast('读取活动时间线失败：' + (e?.message || e), 'err');
  } finally {
    if (seq === loadSeq) {
      loading = false;
      if (abortCtl === ctl) abortCtl = null;
      if (open && hostID === activeHostID()) render();
    }
  }
}

// 向更早时间翻页：带上当前全部过滤条件与服务端游标，把新页并入已加载流。
async function loadEarlier() {
  if (!nextCursor || !pageQuery || loading) return;
  const hostID = activeHostID();
  if (itemsHostID && itemsHostID !== hostID) return;
  const seq = ++loadSeq;
  const ctl = new AbortController();
  abortCtl = ctl;
  loading = true;
  renderChrome();
  // 翻页沿用首屏查询的时间与筛选条件。
  try {
    const res = await apiFor(hostID).activity({ ...pageQuery, cursor: nextCursor }, { signal: ctl.signal });
    if (seq !== loadSeq || !open || hostID !== activeHostID() || (itemsHostID && itemsHostID !== hostID)) return;
    if (res.sources) {
      lastSources = res.sources;
      lastSourcesHost = hostID;
    }
    items = mergeEvents([{ items }, res]);
    itemsHostID = hostID;
    nextCursor = res.nextCursor || '';
    if (!resultHistory.partial) resultHistory = historyStatus(!!pageQuery.history, res.history);
  } catch (e) {
    if (seq !== loadSeq || !open || hostID !== activeHostID() || e?.name === 'AbortError') return;
    toast('读取更早活动失败：' + (e?.message || e), 'err');
  } finally {
    if (seq === loadSeq) {
      loading = false;
      if (abortCtl === ctl) abortCtl = null;
      if (open && hostID === activeHostID()) render();
    }
  }
}

function syncTypeFilters() {
  for (const [key, btn] of chipEls) {
    btn.setAttribute('aria-pressed', state.types.has(key) ? 'true' : 'false');
  }
  if (clearBtn) clearBtn.hidden = state.types.size === 0;
  syncHistoryToggle();
  syncScopeNotice();
}

function syncCustomInputs() {
  if (customEl) customEl.hidden = state.preset !== 'custom';
}

function syncDayInputs() {
  if (dayEl) dayEl.hidden = state.preset !== 'day';
  if (dayInputEl && state.preset === 'day') {
    const shownDay = state.day || localDateString(new Date());
    if (dayInputEl.value !== shownDay) dayInputEl.value = shownDay;
  }
}

function syncHistoryToggle() {
  if (!historyToggleEl) return;
  const allowed = historyAllowed(state.types);
  historyToggleEl.disabled = !allowed;
  historyToggleEl.checked = allowed && state.history;
  const title = allowed
    ? '查询更早的提问和已关闭会话的提问'
    : '所选事件类型不含「用户消息」，无法读取历史会话';
  historyToggleEl.setAttribute('title', title);
  if (historyLabelEl) historyLabelEl.setAttribute('title', title);
}

function syncScopeNotice() {
  if (!scopeEl) return;
  const text = historyNoticeText({
    enabled: resultHistory.requested,
    allowed: historyAllowed(state.types),
    loading,
    status: resultHistory,
  });
  if (scopeEl.textContent !== text) scopeEl.textContent = text;
}

function typeChip(key) {
  const btn = h('button.at-chip', {
    type: 'button', 'aria-pressed': state.types.has(key) ? 'true' : 'false',
    onclick: () => {
      if (state.types.has(key)) state.types.delete(key); else state.types.add(key);
      syncTypeFilters();
      scheduleReload();
    },
  }, TYPE_LABEL.get(key));
  chipEls.set(key, btn);
  return btn;
}

function presetSelect() {
  return h('select.at-select', {
    'aria-label': '时间窗', value: state.preset,
    onchange: (e) => {
      state.preset = e.target.value;
      if (state.preset === 'day' && !state.day) state.day = localDateString(new Date());
      syncCustomInputs();
      syncDayInputs();
      scheduleReload();
    },
  }, h('option', { value: '2h' }, '最近 2 小时'),
     h('option', { value: 'today' }, '今天'),
     h('option', { value: 'day' }, '按天'),
     h('option', { value: 'custom' }, '自定义…'));
}

function customInputs() {
  const from = h('input.at-datetime', { type: 'datetime-local', 'aria-label': '起始时间', value: state.customFrom,
    onchange: (e) => { state.customFrom = e.target.value; scheduleReload(); } });
  const to = h('input.at-datetime', { type: 'datetime-local', 'aria-label': '结束时间', value: state.customTo,
    onchange: (e) => { state.customTo = e.target.value; scheduleReload(); } });
  customEl = h('span.at-custom', { hidden: state.preset !== 'custom' }, from, '至', to);
  return customEl;
}

function stepDay(delta) {
  state.day = dayStep(state.day || localDateString(new Date()), delta);
  if (dayInputEl) dayInputEl.value = state.day;
  scheduleReload();
}

function dayControls() {
  dayInputEl = h('input.at-date', {
    type: 'date', 'aria-label': '选择本地日期', value: state.day,
    onchange: (e) => {
      state.day = e.target.value || localDateString(new Date());
      if (dayInputEl) dayInputEl.value = state.day;
      scheduleReload();
    },
  });
  dayEl = h('span.at-day', { hidden: state.preset !== 'day' },
    h('button.icon-btn.at-day-nav', { type: 'button', title: '前一天', 'aria-label': '前一天', onclick: () => stepDay(-1) }, icon('back')),
    dayInputEl,
    h('button.icon-btn.at-day-nav', { type: 'button', title: '后一天', 'aria-label': '后一天', onclick: () => stepDay(1) }, icon('chevron')));
  return dayEl;
}

function historyControls() {
  historyToggleEl = h('input.at-history-input', {
    type: 'checkbox', 'aria-label': '含历史会话',
    onchange: (e) => {
      state.history = !!e.target.checked;
      syncHistoryToggle();
      syncScopeNotice();
      scheduleReload();
    },
  });
  historyLabelEl = h('label.at-history', historyToggleEl, '含历史会话');
  return historyLabelEl;
}

function buildChrome() {
  onSearchDebounced = debounce((val) => { state.q = val; scheduleReload(); }, 200);
  searchIme = typeof createImeGuard === 'function' ? createImeGuard() : null;
  const q = h('input.at-search', {
    type: 'search', placeholder: '关键字：摘要、路径、Agent 名', 'aria-label': '按关键字过滤活动',
    value: state.q, spellcheck: 'false',
    oninput: (e) => {
      if (e?.isComposing || searchIme?.composing) return;
      onSearchDebounced(e.target.value);
    },
  });
  if (searchIme && typeof bindImeGuard === 'function') bindImeGuard(q, searchIme);
  q.addEventListener?.('compositionend', () => {
    searchJustEndedComposing = true;
    Promise.resolve().then(() => { searchJustEndedComposing = false; });
    onSearchDebounced(q.value);
  });
  searchEl = q;
  // 选项在每次 render 时按已加载事件刷新（打开瞬间 items 还是空的）。
  wsSelEl = h('select.at-select', { 'aria-label': '按工作区过滤',
    onchange: (e) => { state.ws = e.target.value; state.run = ''; scheduleReload(); } });
  runSelEl = h('select.at-select', { 'aria-label': '按 Agent 过滤',
    onchange: (e) => { state.run = e.target.value; scheduleReload(); } });
  headEl = h('div.at-head',
    h('h2', '活动时间线'),
    summaryEl = h('span.at-summary'),
    h('span.fill'),
    presetSelect(), customInputs(), dayControls(), wsSelEl, runSelEl,
    h('button.icon-btn', { type: 'button', title: '关闭 (Esc)', 'aria-label': '关闭活动时间线', onclick: () => closeTimeline() }, icon('x')));
  clearBtn = h('button.at-clear', {
    type: 'button', hidden: state.types.size === 0,
    onclick: () => {
      state.types.clear();
      syncTypeFilters();
      scheduleReload();
    },
  }, '清除类型');
  const filters = h('div.at-filters', { role: 'group', 'aria-label': '事件类型过滤' },
    ...EVENT_TYPES.map(([key]) => typeChip(key)),
    clearBtn);
  scopeEl = h('div.at-scope', { role: 'status', 'aria-live': 'polite' });
  const querybar = h('div.at-querybar', historyControls(), scopeEl);
  moreLocalBtn = h('button.btn.sm.at-more-local', { type: 'button', hidden: true, onclick: () => { shown += PAGE_SIZE; render(); } }, '显示更多');
  moreRemoteBtn = h('button.btn.sm.at-more-remote', { type: 'button', hidden: true, onclick: () => loadEarlier() }, '加载更早的活动');
  listEl = h('div.at-body', { tabindex: '0', 'aria-label': '活动事件列表', role: 'log' });
  overlay = h('section#activity-timeline', { 'data-native-overlay': true, hidden: true, role: 'region', 'aria-label': '活动时间线', tabindex: '-1' },
    headEl, filters, querybar, q, listEl,
    h('div.at-foot',
      h('button.btn.sm.at-sources-btn', { type: 'button', onclick: () => showSources() }, '数据口径与未覆盖项'),
      moreRemoteBtn,
      moreLocalBtn));
  syncHistoryToggle();
  syncScopeNotice();
  document.body.append(overlay);
  if (!hostBound) {
    hostBound = true;
    bus.on('host', () => {
      state.ws = '';
      state.run = '';
      if (wsSelEl) wsSelEl.value = '';
      if (runSelEl) runSelEl.value = '';
      lastSources = null;
      lastSourcesHost = '';
      openTargetSeq++;
      sourcesSeq++;
      sourcesAbortCtl?.abort();
      sourcesAbortCtl = null;
      sourcesInFlight = false;
      closeTimeline({ restore: false });
    });
  }
}

// syncSelects 在数据到达后刷新两个下拉的选项，保留用户当前选择（选中的
// 工作区/Agent 若仍在事件流里就不被重置）。
function syncSelects() {
  if (!wsSelEl || !runSelEl) return;
  if (syncedWsItems !== items) {
    const workspaces = workspaceOptions(items);
    syncedWsIds = new Set(workspaces.map((w) => w.ws));
    const frag = document.createDocumentFragment();
    frag.append(h('option', { value: '' }, '全部工作区'));
    for (const w of workspaces) frag.append(h('option', { value: w.ws }, w.label));
    wsSelEl.replaceChildren(frag);
    syncedWsItems = items;
  }
  const validWs = syncedWsIds.has(state.ws) ? state.ws : '';
  if (wsSelEl.value !== validWs) wsSelEl.value = validWs;
  if (state.ws !== validWs) state.ws = validWs;

  if (syncedAgentsItems !== items) {
    cachedAgents = agentOptions(items);
    syncedAgentsItems = items;
  }
  if (syncedRunItems !== items || syncedRunWs !== state.ws) {
    const agents = state.ws ? cachedAgents.filter((a) => a.ws === state.ws) : cachedAgents;
    syncedRunIds = new Set(agents.map((a) => a.run));
    const frag = document.createDocumentFragment();
    frag.append(h('option', { value: '' }, '全部 Agent'));
    for (const a of agents) frag.append(h('option', { value: a.run }, `${a.label}（${a.ws}）`));
    runSelEl.replaceChildren(frag);
    syncedRunItems = items;
    syncedRunWs = state.ws;
  }
  const validRun = syncedRunIds.has(state.run) ? state.run : '';
  if (runSelEl.value !== validRun) runSelEl.value = validRun;
  if (state.run !== validRun) state.run = validRun;
}

const scheduleReload = debounce(() => { if (!open) return; shown = PAGE_SIZE; load(); }, 120);

function onKey(e) {
  if (!open || !dialog?.isTop() || menuOpen() || e.defaultPrevented) return;
  if (searchIme?.ownsKeyDown?.(e) || isImeOwned(e)) return;
  if (e.key === 'Escape') {
    e.preventDefault(); e.stopPropagation();
    if (searchJustEndedComposing) { searchJustEndedComposing = false; return; }
    if (searchEl && (document.activeElement === searchEl || e.target === searchEl) && (searchEl.value || state.q)) {
      onSearchDebounced?.cancel?.();
      scheduleReload.cancel?.();
      searchEl.value = '';
      state.q = '';
      scheduleReload();
      return;
    }
    closeTimeline();
    return;
  }
  if (e.key === 'Tab' && !e.metaKey && !e.ctrlKey && !e.altKey) {
    const focusables = typeof focusableElements === 'function' ? focusableElements(overlay) : [];
    if (!focusables.length) { e.preventDefault(); e.stopPropagation(); overlay.focus(); return; }
    const i = focusables.indexOf(document.activeElement);
    if (e.shiftKey && i <= 0) { e.preventDefault(); e.stopPropagation(); focusables[focusables.length - 1].focus(); }
    else if (!e.shiftKey && (i < 0 || i >= focusables.length - 1)) { e.preventDefault(); e.stopPropagation(); focusables[0].focus(); }
  }
}

function workspaceMap() {
  const map = new Map();
  for (const w of app.workspaces || []) if (w && !map.has(w.id)) map.set(w.id, w);
  return map;
}

function workspaceContext(wsId, wsObj) {
  if (!wsObj) return '';
  if (wsId === app.wsId && app.ui?.ctx && contextExists(wsObj, app.ui.ctx)) return app.ui.ctx;
  const roots = Array.isArray(wsObj.roots) ? wsObj.roots : [];
  const preferred = wsObj.path && roots.some((r) => r.path === wsObj.path) ? wsObj.path : roots[0]?.path;
  return preferred ? rootKey(preferred) : '';
}

function row(ev, wsById) {
  const target = resolveTarget(ev, { contextOf: (ws, path) => contextOf(wsById.get(ws), path) });
  const isHistory = target.kind === 'history';
  const hasTarget = target.kind === 'file'
    || (isHistory ? !!(target.ws && target.engine && target.session) : !!(target.run || target.terminal));
  const click = () => openTarget(ev, target);
  const title = !hasTarget
    ? (isHistory ? '历史记录缺少会话标识' : '此操作没有关联会话')
    : target.kind === 'file'
      ? `打开文件 ${target.path}`
      : isHistory
        ? (!target.source ? '缺少会话来源，无法打开' : `只读打开历史会话 ${target.session}${target.offset !== null ? '（定位到对应消息）' : ''}`)
        : `回到会话 ${ev.agent || ev.run}`;
  const goIcon = target.kind === 'file' ? 'file' : isHistory ? 'eye' : 'terminal';
  return h('button.at-row', {
    type: 'button', 'data-id': ev.id, 'data-type': ev.type,
    onclick: hasTarget ? click : undefined, disabled: !hasTarget,
    title,
  },
    h('span.at-time', timeTag(ev.at, { seconds: true })),
    h('span.at-type', { 'data-type': ev.type }, TYPE_LABEL.get(ev.type) || ev.type),
    h('span.at-agent', ev.agent || ev.run),
    h('span.at-text', ev.failed ? h('span.at-failed', ev.text + '（失败）') : ev.text,
      ev.path && ev.kind ? h('span.at-kind', ev.kind) : null),
    h('span.at-go', hasTarget ? icon(goIcon) : null));
}

function entrySig(entry) {
  return entry.kind === 'noise'
    ? `n:${entry.key}:${entry.events.length}:${entry.expanded ? '1' : '0'}`
    : `e:${entry.event.id}`;
}

function toggleNoise(key) {
  if (expandedNoise.has(key)) expandedNoise.delete(key); else expandedNoise.add(key);
  render();
  for (const btn of listEl.querySelectorAll('.at-noise-toggle')) {
    const k = btn.dataset?.noiseKey ?? btn.getAttribute?.('data-noise-key');
    if (k === key) { btn.focus?.(); break; }
  }
}

function noiseGroupNode(entry, wsById) {
  const s = noiseSummary(entry.events);
  const parts = [];
  if (s.grant) parts.push(`授权 ${s.grant}`);
  if (s.revoke) parts.push(`撤销 ${s.revoke}`);
  const detail = parts.length ? `（${parts.join('、')}）` : '';
  const label = `浏览器连接 · ${s.count} 条${detail}`;
  const toggle = h('button.at-noise-toggle', {
    type: 'button', 'data-noise-key': entry.key, 'aria-expanded': entry.expanded ? 'true' : 'false',
    title: '查看没有指定标签或会话的授权与撤销记录',
    onclick: () => toggleNoise(entry.key),
  }, icon(entry.expanded ? 'chevronDown' : 'chevron'),
    h('span.at-noise-label', label),
    h('span.at-noise-action', entry.expanded ? '收起' : '展开查看'));
  if (!entry.expanded) return h('div.at-noise-group', toggle);
  return h('div.at-noise-group.at-noise-open', toggle,
    h('div.at-noise-rows', ...entry.events.map((ev) => row(ev, wsById))));
}

function entryNode(entry, wsById) {
  return entry.kind === 'noise' ? noiseGroupNode(entry, wsById) : row(entry.event, wsById);
}

async function openTarget(ev, target) {
  const hostID = itemsHostID || activeHostID();
  if (!open || hostID !== activeHostID()) return;
  const seq = ++openTargetSeq;
  const intent = typeof beginNavigation === 'function' ? beginNavigation() : () => true;
  const stillValid = () => open && seq === openTargetSeq && intent() && activeHostID() === hostID;
  try {
    if (target.kind === 'history') {
      const spec = historyOpenSpec(ev, target);
      if (!spec.ok) { toast(spec.message, 'warn'); return; }
      const wsObj = (app.workspaces || []).find((w) => w && w.id === spec.ws);
      if (!wsObj) { toast('这个会话所在的工作区已经不存在了', 'warn'); return; }
      const ctx = workspaceContext(spec.ws, wsObj);
      if (!ctx) { toast('这个会话所在的工作区没有可用上下文', 'warn'); return; }
      if (!stillValid()) return;
      // 接收方会同步接管导航，先释放时间线弹层。
      closeTimeline({ restore: false });
      bus.emit('session-open', {
        hostID, ws: spec.ws, ctx, match: spec.match, query: '',
        session: { ...spec.session, ws: spec.ws, context: ctx },
      });
      return;
    }
    if (target.kind === 'file') {
      if (target.ws && target.ws !== app.wsId) {
        if (!app.workspaces.some((w) => w.id === target.ws)) { toast('文件所在工作区已经不存在了', 'warn'); return; }
        await switchWorkspaceFn(target.ws, target.ctx, { intent });
        if (!stillValid() || app.wsId !== target.ws) return;
      }
      const pane = openFileView({ hostID, ws: target.ws, path: target.path, line: target.line || undefined, ctx: target.ctx, intent });
      if (!stillValid()) return;
      if (!pane) { toast('无法打开这个文件', 'warn'); return; }
      // 落点在另一块面板，关闭时间线并把焦点交给文件标签。
      closeTimeline({ restore: false });
      return;
    }
    // 会话点回：与总览卡片同一条导航路径，成功后导航会自己聚焦终端。
    const ok = await openAgentFn({ hostID, ws: target.ws, run: target.run, terminal: target.terminal }, { intent });
    if (!stillValid() || ok === false) return;
    closeTimeline({ restore: false });
  } catch (e) {
    if (!stillValid()) return;
    toast('打开目标失败：' + (e?.message || e), 'err');
  }
}

function renderChrome() {
  if (!overlay) return;
  if (loading) summaryEl.textContent = '读取中…';
  syncScopeNotice();
}

function render() {
  if (!overlay) return;
  syncSelects();
  const filterSig = `${state.ws}\0${state.run}\0${state.q}\0${[...state.types].sort().join(',')}`;
  if (cachedFilteredItems !== items || cachedFilterSig !== filterSig) {
    cachedFiltered = filterEvents(items, { ws: state.ws, run: state.run, types: state.types, q: state.q });
    cachedFilteredItems = items;
    cachedFilterSig = filterSig;
  }
  const { items: visible, hasMore } = pageOf(cachedFiltered, shown, 0);
  const entries = collapseNoise(visible, { expanded: expandedNoise, searching: !!state.q.trim() });
  const entrySigs = entries.map(entrySig);
  const total = cachedFiltered.length;
  if (loading && !items.length) {
    listEl.replaceChildren(h('div.at-empty', '正在读取活动…'));
    renderedItemsRef = null; renderedFilterSig = ''; renderedWorkspacesRef = null; renderedCount = 0; renderedEntrySigs = [];
  } else if (!items.length) {
    listEl.replaceChildren(h('div.at-empty', '这个时间窗内没有匹配的活动。'));
    renderedItemsRef = null; renderedFilterSig = ''; renderedWorkspacesRef = null; renderedCount = 0; renderedEntrySigs = [];
  } else {
    const canAppend = renderedItemsRef === items && renderedFilterSig === filterSig
      && renderedWorkspacesRef === app.workspaces && renderedCount > 0
      && entries.length >= renderedCount && renderedEntrySigs.length === renderedCount
      && renderedEntrySigs.every((sig, i) => entrySigs[i] === sig);
    if (canAppend) {
      if (entries.length > renderedCount) {
        const wsById = workspaceMap();
        const frag = document.createDocumentFragment();
        for (let i = renderedCount; i < entries.length; i++) frag.append(entryNode(entries[i], wsById));
        listEl.append(frag);
        renderedCount = entries.length;
        renderedEntrySigs = entrySigs;
      }
    } else {
      const frag = document.createDocumentFragment();
      if (entries.length) {
        const wsById = workspaceMap();
        for (let i = 0; i < entries.length; i++) frag.append(entryNode(entries[i], wsById));
      }
      listEl.replaceChildren(frag);
      renderedItemsRef = items;
      renderedFilterSig = filterSig;
      renderedWorkspacesRef = app.workspaces;
      renderedCount = entries.length;
      renderedEntrySigs = entrySigs;
    }
  }
  if (!loading) summaryEl.textContent = `共 ${total} 条${nextCursor ? '，更早活动可继续加载' : ''}`;
  syncScopeNotice();
  moreLocalBtn.hidden = !hasMore;
  moreLocalBtn.textContent = `显示更多（已显示 ${visible.length}/${total}）`;
  if (moreRemoteBtn) {
    moreRemoteBtn.hidden = !nextCursor || loading;
    moreRemoteBtn.disabled = loading;
    moreRemoteBtn.textContent = loading ? '读取中…' : '加载更早的活动';
  }
}

export function initTimeline({ openAgent, switchWorkspace } = {}) {
  openAgentFn = openAgent;
  switchWorkspaceFn = switchWorkspace;
  if (!overlay) buildChrome();
}

export function openTimeline() {
  ensureStylesheet('activity-timeline', asset('/css/activity-timeline.css'));
  if (!overlay) initTimeline();
  if (open) { overlay.focus(); return true; }
  open = true;
  prevEl = document.activeElement;
  prevTarget = captureFocusTarget(prevEl);
  dialog = registerDialog({
    close: () => closeTimeline({ restore: false }),
    onShortcut: (id) => { if (id === 'closeTab' || id === 'activityTimeline') closeTimeline(); },
  });
  document.addEventListener('keydown', onKey, true);
  overlay.hidden = false;
  overlay.focus();
  load();
  return true;
}

export function closeTimeline({ restore = true } = {}) {
  if (!open) return false;
  open = false;
  loading = false;
  loadSeq++; // 作废一切在途响应
  openTargetSeq++;
  sourcesSeq++;
  sourcesAbortCtl?.abort();
  sourcesAbortCtl = null;
  sourcesInFlight = false;
  abortCtl?.abort();
  abortCtl = null;
  onSearchDebounced?.cancel?.();
  scheduleReload.cancel?.();
  searchIme?.reset?.();
  searchJustEndedComposing = false;
  document.removeEventListener('keydown', onKey, true);
  dialog?.remove();
  dialog = null;
  items = []; nextCursor = ''; shown = PAGE_SIZE; // 关闭即释放
  resetCaches();
  overlay.hidden = true;
  listEl.replaceChildren();
  const el = prevEl, target = prevTarget;
  prevEl = null;
  prevTarget = null;
  if (restore) restoreFocus(el, target);
  return true;
}

export const timelineOpen = () => open;

export function toggleTimeline() {
  return open ? closeTimeline() : openTimeline();
}

// 数据口径说明：展示各类来源和明确的采集范围。
export async function showSources() {
  if (sourcesInFlight) return;
  const startedOpen = open;
  const seq = ++sourcesSeq;
  const hostID = activeHostID();
  let ctl = null;
  sourcesInFlight = true;
  try {
    let sources = lastSources && lastSourcesHost === hostID ? lastSources : null;
    if (!sources) {
      ctl = new AbortController();
      sourcesAbortCtl = ctl;
      const res = await apiFor(hostID).activity(buildQuery({ limit: 1 }), { signal: ctl.signal });
      if (seq !== sourcesSeq || ctl.signal.aborted || (startedOpen && !open) || activeHostID() !== hostID) return;
      sources = res.sources || {};
      if (res.sources) {
        lastSources = res.sources;
        lastSourcesHost = hostID;
      }
    } else if (seq !== sourcesSeq || (startedOpen && !open) || activeHostID() !== hostID) {
      return;
    }
    const missing = sources.missing || [];
    await modal({
      title: '时间线数据口径',
      body: h('div.at-sources',
        h('p', '范围与查询状态：', historyNoticeText({
          enabled: resultHistory.requested,
          allowed: historyAllowed(state.types),
          loading,
          status: resultHistory,
        })),
        h('p', '按需读取会话记录、审批与浏览器审计：'),
        h('ul', Object.entries(sources).filter(([k]) => k !== 'missing').map(([k, v]) =>
          h('li', h('strong', TYPE_LABEL.get(k) || k), '：', String(v)))),
        missing.length ? h('div', h('h4', '未覆盖'), h('ul', missing.map((m) => h('li', String(m))))) : null),
      buttons: [{ label: '知道了', value: true, primary: true }],
    });
  } catch (e) {
    if (seq !== sourcesSeq || ctl?.signal.aborted || (startedOpen && !open) || activeHostID() !== hostID || e?.name === 'AbortError') return;
    toast('读取数据口径失败：' + (e?.message || e), 'err');
  } finally {
    if (seq === sourcesSeq) {
      sourcesInFlight = false;
      if (sourcesAbortCtl === ctl) sourcesAbortCtl = null;
    }
  }
}
