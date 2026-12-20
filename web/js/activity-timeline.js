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
import { contextOf } from './contexts.js';
import { modal, toast, registerDialog, menuOpen } from './ui.js';
import { isImeOwned, createImeGuard, bindImeGuard } from './ime.js';
import { focusableElements, captureFocusTarget, restoreFocus } from './focus.js';
import { beginNavigation } from './navigation.js';
import { openFileView } from './file-view.js';
import {
  EVENT_TYPES, TYPE_LABEL, timeWindow, mergeEvents, filterEvents, pageOf,
  buildQuery, resolveTarget, agentOptions, workspaceOptions,
} from './activity-timeline-model.js';

const PAGE_SIZE = 200; // 一次渲染的最大行数，超出本地分页，避免长列表卡顿
let overlay = null, headEl = null, listEl = null, moreLocalBtn = null, moreRemoteBtn = null, summaryEl = null;
let wsSelEl = null, runSelEl = null, customEl = null, clearBtn = null;
let searchEl = null, searchIme = null, onSearchDebounced = null, searchJustEndedComposing = false;
const chipEls = new Map();
let open = false, loading = false, loadSeq = 0, abortCtl = null, dialog = null;
let openTargetSeq = 0, sourcesSeq = 0, sourcesAbortCtl = null, sourcesInFlight = false;
let prevEl = null, prevTarget = null;
let items = [], itemsHostID = ''; // 已加载页合并去重后的升序事件
let nextCursor = '';
let shown = PAGE_SIZE; // 本地已展开的渲染窗口
let openAgentFn = null, switchWorkspaceFn = null, hostBound = false;

let lastSources = null, lastSourcesHost = '';
let syncedWsItems = null, syncedWsIds = new Set();
let syncedAgentsItems = null, cachedAgents = [];
let syncedRunItems = null, syncedRunWs = '', syncedRunIds = new Set();
let cachedFilteredItems = null, cachedFilterSig = '', cachedFiltered = [];
let renderedItemsRef = null, renderedFilterSig = '', renderedWorkspacesRef = null, renderedCount = 0;

function resetCaches() {
  itemsHostID = '';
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
}

// 面板自己的过滤状态；每次改动都重新请求（服务端过滤+分页是权威结果）。
const state = {
  preset: '2h', customFrom: '', customTo: '',
  ws: '', run: '', types: new Set(), q: '',
};

async function load() {
  const seq = ++loadSeq;
  abortCtl?.abort();
  const ctl = new AbortController();
  abortCtl = ctl;
  loading = true;
  renderChrome();
  const win = timeWindow(state.preset, new Date(), { from: state.customFrom, to: state.customTo });
  if (state.preset === 'custom' && !win.from) {
    items = []; nextCursor = ''; loading = false;
    if (abortCtl === ctl) abortCtl = null;
    if (open) render();
    return;
  }
  const hostID = activeHostID();
  try {
    const res = await apiFor(hostID).activity(buildQuery({
      from: win.from, to: win.to, ws: state.ws, run: state.run,
      types: [...state.types], q: state.q, limit: 500,
    }), { signal: ctl.signal });
    if (seq !== loadSeq || !open || hostID !== activeHostID()) return; // 一次更新的请求作废
    if (res.sources) {
      lastSources = res.sources;
      lastSourcesHost = hostID;
    }
    items = mergeEvents([res]);
    itemsHostID = hostID;
    nextCursor = res.nextCursor || '';
    shown = PAGE_SIZE;
  } catch (e) {
    if (seq !== loadSeq || !open || hostID !== activeHostID() || e?.name === 'AbortError') return;
    items = []; itemsHostID = ''; nextCursor = '';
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
  if (!nextCursor || loading) return;
  const hostID = activeHostID();
  if (itemsHostID && itemsHostID !== hostID) return;
  const seq = ++loadSeq;
  const ctl = new AbortController();
  abortCtl = ctl;
  loading = true;
  renderChrome();
  const win = timeWindow(state.preset, new Date(), { from: state.customFrom, to: state.customTo });
  try {
    const res = await apiFor(hostID).activity(buildQuery({
      from: win.from, to: win.to, ws: state.ws, run: state.run,
      types: [...state.types], q: state.q, limit: 500, cursor: nextCursor,
    }), { signal: ctl.signal });
    if (seq !== loadSeq || !open || hostID !== activeHostID() || (itemsHostID && itemsHostID !== hostID)) return;
    if (res.sources) {
      lastSources = res.sources;
      lastSourcesHost = hostID;
    }
    items = mergeEvents([{ items }, res]);
    itemsHostID = hostID;
    nextCursor = res.nextCursor || '';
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
}

function syncCustomInputs() {
  if (customEl) customEl.hidden = state.preset !== 'custom';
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
      syncCustomInputs();
      scheduleReload();
    },
  }, h('option', { value: '2h' }, '最近 2 小时'),
     h('option', { value: 'today' }, '今天'),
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
    presetSelect(), customInputs(), wsSelEl, runSelEl,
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
  moreLocalBtn = h('button.btn.sm.at-more-local', { type: 'button', hidden: true, onclick: () => { shown += PAGE_SIZE; render(); } }, '显示更多');
  moreRemoteBtn = h('button.btn.sm.at-more-remote', { type: 'button', hidden: true, onclick: () => loadEarlier() }, '加载更早的活动');
  listEl = h('div.at-body', { tabindex: '0', 'aria-label': '活动事件列表', role: 'log' });
  overlay = h('section#activity-timeline', { 'data-native-overlay': true, hidden: true, role: 'region', 'aria-label': '活动时间线', tabindex: '-1' },
    headEl, filters, q, listEl,
    h('div.at-foot',
      h('button.btn.sm.at-sources-btn', { type: 'button', onclick: () => showSources() }, '数据口径与未覆盖项'),
      moreRemoteBtn,
      moreLocalBtn));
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

function row(ev, wsById) {
  const target = resolveTarget(ev, { contextOf: (ws, path) => contextOf(wsById.get(ws), path) });
  const hasTarget = target.kind === 'file' || !!(target.run || target.terminal);
  const click = () => openTarget(ev, target);
  return h('button.at-row', {
    type: 'button', 'data-id': ev.id, 'data-type': ev.type,
    onclick: hasTarget ? click : undefined, disabled: !hasTarget,
    title: !hasTarget ? '此操作没有关联会话' : target.kind === 'file' ? `打开文件 ${target.path}` : `回到会话 ${ev.agent || ev.run}`,
  },
    h('span.at-time', timeTag(ev.at, { seconds: true })),
    h('span.at-type', { 'data-type': ev.type }, TYPE_LABEL.get(ev.type) || ev.type),
    h('span.at-agent', ev.agent || ev.run),
    h('span.at-text', ev.failed ? h('span.at-failed', ev.text + '（失败）') : ev.text,
      ev.path && ev.kind ? h('span.at-kind', ev.kind) : null),
    h('span.at-go', hasTarget ? icon(target.kind === 'file' ? 'file' : 'terminal') : null));
}

async function openTarget(ev, target) {
  const hostID = itemsHostID || activeHostID();
  if (!open || hostID !== activeHostID()) return;
  const seq = ++openTargetSeq;
  const intent = typeof beginNavigation === 'function' ? beginNavigation() : () => true;
  const stillValid = () => open && seq === openTargetSeq && intent() && activeHostID() === hostID;
  try {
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
  const total = cachedFiltered.length;
  if (loading && !items.length) {
    listEl.replaceChildren(h('div.at-empty', '正在读取活动…'));
    renderedItemsRef = null; renderedFilterSig = ''; renderedWorkspacesRef = null; renderedCount = 0;
  } else if (!items.length) {
    listEl.replaceChildren(h('div.at-empty', '这个时间窗内没有匹配的活动。'));
    renderedItemsRef = null; renderedFilterSig = ''; renderedWorkspacesRef = null; renderedCount = 0;
  } else {
    const canAppend = renderedItemsRef === items && renderedFilterSig === filterSig && renderedWorkspacesRef === app.workspaces && renderedCount > 0 && visible.length >= renderedCount;
    if (canAppend) {
      if (visible.length > renderedCount) {
        const wsById = workspaceMap();
        const frag = document.createDocumentFragment();
        for (let i = renderedCount; i < visible.length; i++) frag.append(row(visible[i], wsById));
        listEl.append(frag);
        renderedCount = visible.length;
      }
    } else {
      const frag = document.createDocumentFragment();
      if (visible.length) {
        const wsById = workspaceMap();
        for (let i = 0; i < visible.length; i++) frag.append(row(visible[i], wsById));
      }
      listEl.replaceChildren(frag);
      renderedItemsRef = items;
      renderedFilterSig = filterSig;
      renderedWorkspacesRef = app.workspaces;
      renderedCount = visible.length;
    }
  }
  if (!loading) summaryEl.textContent = `共 ${total} 条${nextCursor ? '，更早活动可继续加载' : ''}`;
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
