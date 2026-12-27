// Right-sidebar 「智能体会话历史」 (Orca's AI Vault panel): the Vault's
// existing read model, browsed without leaving the workspace. It reuses the
// Vault's one bounded list request and its detail request; nothing here reads
// transcripts for a row it is not asked about. Opening the panel, switching
// scope/host, typing or a changed title on the shared Agent feed is what reads.
import { h, icon, cliLogo, cliLabel, bus, timeTag, soon, morph } from './util.js';
import { apiFor } from './api.js';
import { localSearchHint } from './dependency-error.js';
import { externalSessionsPanel } from './external-sessions.js';
import { app } from './state.js';
import { activeHostID, hostDirectory } from './host-client.js';
import { modal, toast, toastError, contextMenu, confirmDialog } from './ui.js';
import { isImeOwned, createImeGuard, bindImeGuard } from './ime.js';
import { copyText } from './clipboard.js';
import { cachedProfiles, refreshProfiles } from './profiles-cache.js';
import { sessionCliChoice, snippetParts, matchRoleLabel } from './sessions-model.js';
import { vaultKey, vaultResumeTarget } from './session-vault-model.js';
import { sessionFavoriteButton, sameFavorite } from './session-favorites.js';
import { sessionDragAttrs } from './session-drop.js';
import { setRightPanel, rightPanel } from './file-explorer.js';
import {
  historyScopeAvailability, historyScope, historyScopeFilters, historyQuery, HISTORY_PAGE,
  sortHistoryRows, groupHistoryRows, historyCountText,
  historyTitle, historyPreview, historyRowMeta, historyHosts, historyEmpty,
} from './agent-history-model.js';

const SORT_LABELS = { updated: '最后更新', created: '创建时间' };

let root = null, listEl, countEl, bannerEl, moreEl, searchEl, bodyBtn, sortBtn, hostSel, refreshBtn, scopeButtons, favoritesBtn;
let mounted = false;
let active = false;
let generation = 0, request = null, timer = 0, searchTimer = 0;
let searchSetup = '';
let rows = [], total = 0, nextOffset = 0, loadedOffset = 0, loading = false, error = '', scan = {};
let rowQuery = '';
let rowScan = {};
let replacementPending = false;
let resultQuery = '';
let loadedOnce = false;
let panelVisible = false;
let selectedKey = '';
let panelHost = activeHostID(), hostPinned = false;
let sort = 'updated', scope = 'workspace';
let profiles = [];
let pendingOpen = null, external = null;
const filters = { engine: '', project: '', ws: '', who: '', hideEmpty: true, favorites: false, q: '', body: false, task: '', end: '' };
const collapsed = new Set();
const picked = new Map();
const agentTitles = new Map();
const titleChanges = new Map(); // host → workspaces with changed display titles
const scanningHosts = new Set();

const currentHost = () => panelHost || activeHostID();
const hostIsActive = () => currentHost() === activeHostID();
const availability = () => historyScopeAvailability({
  hostMatches: hostIsActive(), wsId: app.wsId, projectId: app.ws?.projectId,
});
const currentScope = () => historyScope(scope, availability());
const effectiveFilters = () => ({ ...filters, ...historyScopeFilters(currentScope(), { wsId: app.wsId, projectId: app.ws?.projectId }) });
const visible = () => mounted && active && !document.hidden && root?.isConnected
  && !root.closest('[hidden], #main.settings-active');

// A normal working/state/clock event leaves history alone. Remember only the
// resolved title, and merge actual changes per host/workspace on the existing
// feed; no second subscription or polling timer is needed.
const refreshTitlesSoon = soon(() => {
  // A force during an active scan is coalesced by the server. Hold actual
  // title changes until that scan finishes, then request one merged rescan.
  if (!visible()) { syncPanelVisibility(); return; }
  if (!loading && !scanningHosts.has(currentHost()) && hasTitleChanges()) reload();
}, 80);

function observeTitle(host, ws, agent, { notify = true, fromCard = false } = {}) {
  if (!ws || !agent?.run) return;
  if (!agent.removed && typeof agent.title !== 'string') return;
  let byWs = agentTitles.get(host);
  if (agent.removed) {
    const byRun = byWs?.get(ws);
    if (byRun) {
      byRun.delete(agent.run);
      if (!byRun.size) {
        byWs.delete(ws);
        if (!byWs.size) agentTitles.delete(host);
      }
    }
    return;
  }
  if (!byWs) { byWs = new Map(); agentTitles.set(host, byWs); }
  let byRun = byWs.get(ws);
  if (!byRun) { byRun = new Map(); byWs.set(ws, byRun); }
  const seen = byRun.get(agent.run) || {};
  // Card listings can trail the native event. An unchanged cached card is
  // not another title change and must not roll the notification cursor back.
  if (fromCard && seen.cardTitle === agent.title) return;
  if (fromCard) seen.cardTitle = agent.title;
  const old = seen.title;
  seen.title = agent.title;
  byRun.set(agent.run, seen);
  if (!notify || old === agent.title) return;
  rememberTitleChange(host, ws);
  refreshTitlesSoon();
}

function rememberTitleChange(host, ws) {
  if (!titleChanges.has(host)) titleChanges.set(host, new Set());
  titleChanges.get(host).add(ws);
}

function observeCards(host, ws, notify = true) {
  for (const [id, cards] of app.agentsByWs.bound(host)) {
    if (ws && ws !== id) continue;
    for (const agent of cards) observeTitle(host, id, agent, { notify, fromCard: true });
  }
}

function titleWorkspaceVisible(ws) {
  const filters = effectiveFilters();
  if (filters.ws) return filters.ws === ws;
  return !filters.project || app.workspaces.some(w => w.id === ws && w.projectId === filters.project);
}

function hasTitleChanges() {
  return [...(titleChanges.get(currentHost()) || [])].some(titleWorkspaceVisible);
}

function takeTitleChanges() {
  const pending = titleChanges.get(currentHost());
  const changed = [];
  for (const ws of pending || []) if (titleWorkspaceVisible(ws)) { pending.delete(ws); changed.push(ws); }
  if (!pending?.size) titleChanges.delete(currentHost());
  return changed;
}

function suspendRead() {
  clearTimeout(timer); timer = 0;
  if (request) replacementPending = true;
  request?.abort(); request = null;
  generation++;
  loading = false;
}

function setActive(next) {
  active = !!next;
  panelVisible = !!visible();
  if (!active) {
    suspendRead();
    replacementPending = false;
  }
}

function syncPanelVisibility() {
  if (external) return external.sync();
  const next = !!visible();
  // Layout events also fire on resize and sash moves. Only a real visibility
  // transition may interrupt a read or resume its pending replacement.
  if (next === panelVisible) return;
  panelVisible = next;
  if (!next) { suspendRead(); return; }
  if (!loadedOnce || scan.scanning || replacementPending || hasTitleChanges()) reload();
}

// ---------- reads ----------

function profilesFor(host) {
  const cached = cachedProfiles(host);
  return cached ? Promise.resolve(cached) : refreshProfiles(host).catch(() => []);
}

function refreshProfilesSoon(host = currentHost()) {
  profilesFor(host).then((list) => { if (host === currentHost()) profiles = list; }, () => { /* the picker says what it has */ });
}

async function load({ offset = 0, append = false, refresh = false } = {}) {
  clearTimeout(timer); timer = 0;
  const mine = ++generation;
  const host = currentHost();
  request?.abort(); request = null;
  loading = false;
  const query = historyQuery({ ...effectiveFilters(), body: filters.body }, offset);
  const source = { ...query }; delete source.offset;
  const sourceKey = JSON.stringify([host, source]);
  // A same-query refresh replaces every page the user loaded, not just the
  // first one. Keep the old range mounted until all its pages have answered.
  const reloadThrough = !append && offset === 0 && sourceKey === rowQuery ? loadedOffset : 0;
  // A refresh may keep the same rows visible; another host or filter must
  // clear its old rows before the new request can leave them actionable.
  if (sourceKey !== rowQuery) {
    rows = []; total = 0; nextOffset = 0; loadedOffset = 0; selectedKey = ''; rowQuery = sourceKey;
    replacementPending = false; loadedOnce = false;
  }
  // Hidden scope changes still cancel the old replacement. The new scope's
  // first read starts when the panel becomes visible again.
  panelVisible = !!visible();
  if (!panelVisible) { replacementPending = true; return; }
  // Abort above returns the old request's invalidations synchronously. Only
  // take those belonging to this host/scope, and leave mid-scan changes queued.
  const titleRefresh = !append && offset === 0 && !scanningHosts.has(host) ? takeTitleChanges() : [];
  refresh = !!titleRefresh.length || refresh;
  const ctl = request = new AbortController();
  const restoreTitleChanges = () => {
    // Transfer ownership once; late aborts/responses cannot restore it again.
    for (const ws of titleRefresh.splice(0)) rememberTitleChange(host, ws);
  };
  ctl.signal.addEventListener('abort', restoreTitleChanges, { once: true });
  loading = true; error = ''; searchSetup = '';
  paintLive();
  if (!rows.length) paintRows();
  try {
    const requestedThrough = append ? Math.max(loadedOffset, offset) : Math.max(offset, reloadThrough);
    const sameScan = (left, right) => !!left?.scanning === !!right?.scanning && left?.generation === right?.generation;
    let pages, result, stable = false, replace = !append, startOffset = offset;
    // Allow one immediate consistency re-read, then yield to the existing
    // refresh timer. A cold scan can publish a new generation every 32 files.
    for (let pass = 0; pass < 2; pass++) {
      pages = [];
      let pageOffset = startOffset;
      do {
        result = await apiFor(host).sessionVault({
          ...query, offset: pageOffset,
          // A refresh forces only its first request. All later pages,
          // consistency re-reads and scan-completion reads reuse that scan.
          ...(refresh && pass === 0 && pages.length === 0 ? { refresh: '1' } : {}),
        }, ctl.signal);
        if (mine !== generation || host !== currentHost() || !visible()) {
          if (mine === generation) { replacementPending = true; panelVisible = !!visible(); }
          return;
        }
        if (result.scan?.scanning) scanningHosts.add(host);
        else scanningHosts.delete(host);
        pages.push(result);
        pageOffset += HISTORY_PAGE;
      } while (pageOffset <= requestedThrough && (result.nextOffset || result.scan?.scanning || result.truncated));
      // Body-search pages can read a growing transcript without a new index
      // generation. Overlap means the result shifted; deduplicating it would
      // silently drop the displaced entry when the last page says nextOffset=0.
      const seen = new Set((replace ? [] : rows).map(vaultKey));
      let distinct = true;
      for (const page of pages) for (const row of page.sessions || []) {
        const key = vaultKey(row);
        if (seen.has(key)) distinct = false;
        else seen.add(key);
      }
      // Appending also has to agree with the mounted rows. A new snapshot or
      // scan completion requires replacing the entire requested range.
      const firstScan = pages[0].scan || {};
      stable = distinct && pages.every(page => sameScan(page.scan, firstScan))
        && (replace || !rows.length || sameScan(rowScan, firstScan));
      if (stable) break;
      replacementPending = true;
      replace = true;
      startOffset = 0;
    }
    // Scan progress is current even when the old, consistent rows stay mounted.
    scan = result.scan || {};
    if (stable) {
      replacementPending = false;
      const incoming = pages.flatMap((page) => page.sessions || []);
      rows = replace ? incoming : rows.concat(incoming);
      rowScan = scan;
      resultQuery = query.q;
      total = Number.isFinite(result.total) ? result.total : rows.length;
      nextOffset = result.nextOffset || 0;
      const lastAvailable = total ? Math.floor((total - 1) / HISTORY_PAGE) * HISTORY_PAGE : 0;
      loadedOffset = scan.scanning || result.truncated ? requestedThrough : Math.min(requestedThrough, lastAvailable);
    } else {
      loadedOffset = requestedThrough;
    }
    loading = false;
    loadedOnce = true;
    paint();
    titleRefresh.length = 0;
    if (hasTitleChanges() && !scan.scanning) refreshTitlesSoon();
    // A running scan or an unfinished replacement re-reads the loaded range
    // shortly; a stable, completed scan needs no timer.
    if ((replacementPending || scan.scanning) && visible()) timer = setTimeout(() => load({ offset: 0 }), 700);
  } catch (e) {
    if (e?.name === 'AbortError') return;
    if (mine !== generation || host !== currentHost() || !visible()) return;
    loading = false;
    if (e?.body?.dependency === 'rg') {
      searchSetup = e.body.installation?.managed === false ? 'local' : 'managed';
      error = searchSetup === 'local' ? localSearchHint : '搜索对话正文需要 ripgrep（rg），可在会话库安装。';
    } else error = `读取失败：${e?.message || e}`;
    paint();
  } finally {
    // Hidden successes, failures and AbortError share the same recovery state.
    // Superseded reads must not change the replacement's visibility or work.
    if (mine === generation && host === currentHost() && !visible()) {
      replacementPending = true;
      syncPanelVisibility();
    }
    // Covers every ignored page response as well as failures and AbortError.
    restoreTitleChanges();
    ctl.signal.removeEventListener('abort', restoreTitleChanges);
    if (request === ctl) { request = null; loading = false; }
  }
}

const reload = () => load({ offset: 0 });

function retry() {
  if (searchSetup === 'managed') bus.emit('run', 'sessionLibraryManage');
  else reload();
}

// ---------- host ----------

function refreshHostChoices() {
  if (!hostSel) return;
  const choices = historyHosts(hostDirectory().list(), activeHostID());
  hostSel.replaceChildren(...choices.map((c) => h('option', { value: c.id }, c.label)));
  if (!choices.some((c) => c.id === panelHost)) {
    panelHost = activeHostID();
    profiles = cachedProfiles(panelHost) || [];
    refreshProfilesSoon();
  }
  hostSel.value = panelHost;
  hostSel.hidden = choices.length <= 1;
  hostSel.title = `读取 ${choices.find((c) => c.id === panelHost)?.label || panelHost} 上的会话`;
}

function followActiveHost() {
  if (hostPinned || panelHost === activeHostID()) return false;
  panelHost = activeHostID();
  refreshHostChoices();
  profiles = cachedProfiles(panelHost) || [];
  refreshProfilesSoon();
  return true;
}

// ---------- paint ----------

function rowAction(label, iconName, onClick, disabled = false, reason = '') {
  return h('button.ahp-row-act', {
    key: label, type: 'button', title: reason || label, 'aria-label': label, disabled,
    onclick: (e) => { e.stopPropagation(); if (!disabled) onClick(e); },
  }, icon(iconName));
}

function openRecord(s, { match = s.matches?.[0] || null, query = resultQuery, hostID = currentHost() } = {}) {
  if (!s.ws) { toast('这个会话没有归属工作区，只能查看本地日志', 'warn'); return; }
  bus.emit('session-open', { hostID, session: s, ws: s.ws, ctx: s.context, match, query });
}

function selectRow(node, s) {
  selectedKey = vaultKey(s);
  for (const row of listEl.querySelectorAll('.ahp-row')) row.classList.toggle('selected', row === node);
}

function rowNode(s) {
  const meta = historyRowMeta(s);
  const title = historyTitle(s);
  const preview = historyPreview(s);
  const updated = timeTag(s.ended || s.updated, { kind: 'rel', cls: '.ahp-when' });
  const canResume = !s.empty && (hostIsActive() || !!s.ws);
  const host = currentHost();
  const recordOptions = { hostID: host, query: resultQuery };
  const resumeReason = s.empty ? '空会话没有可续接的内容' : !canResume ? '这个会话没有归属工作区' : '在新终端里续接这个会话';
  return h('div.ahp-row', {
    key: `session:${host}:${vaultKey(s)}`, role: 'listitem', tabindex: '0', class: selectedKey === vaultKey(s) ? 'selected' : '',
    dataset: { session: s.id, engine: s.engine, host },
    ...sessionDragAttrs(s, { hostID: host, onDrop: (session, target) => resumeSession(session, target, host) }),
    'aria-label': [s.title || title, s.favorite ? '已收藏' : '', meta.name, `${meta.messages} 条消息`, meta.ended?.short, meta.workspace, updated?.textContent].filter(Boolean).join('，'),
    onclick: (e) => { if (!e.target.closest('button')) selectRow(e.currentTarget, s); },
    onkeydown: (e) => rowKeydown(e, e.currentTarget, s, recordOptions),
    oncontextmenu: (e) => { e.preventDefault(); e.stopPropagation(); showMore(s, e.currentTarget); },
  },
  h('div.ahp-row-head',
    h('span.ahp-row-title', { title }, s.favorite ? h('span.ahp-favorite-mark', { 'aria-hidden': 'true' }, '★') : null, title),
    h('div.ahp-row-acts',
      sessionFavoriteButton(s, { hostID: host, className: 'ahp-row-act', isCurrent: () => visible() && host === currentHost() }),
      rowAction('在新终端里续接', 'terminal', () => void resumeSession(s, null, host), !canResume, resumeReason),
      rowAction('查看记录', 'eye', () => openRecord(s, recordOptions), !s.ws, s.ws ? '只读打开这条会话' : '这个会话没有归属工作区'),
      rowAction('更多操作', 'more', (e) => showMore(s, e.currentTarget.closest('.ahp-row'))))),
  preview ? h('div.ahp-row-preview', { title: preview }, preview) : null,
  s.matches?.length ? h('div.session-snippets', ...s.matches.map((match) => h('button.vault-snippet.session-snippet', {
    type: 'button', title: s.ws ? '打开到这条消息（只读）' : '这个会话没有归属工作区', disabled: !s.ws,
    onclick: (e) => { e.stopPropagation(); openRecord(s, { ...recordOptions, match }); },
  }, h('span.role', matchRoleLabel(match.role)), ...snippetParts(match.snippet, match.ranges).map((part) => part.hit ? h('mark', part.text) : part.text)))) : null,
  h('div.ahp-row-meta',
    h('span.ahp-row-cli', cliLogo(meta.cli, s.engine), h('span.ahp-row-cli-name', meta.name)),
    h('span.ahp-row-dot', '·'), h('span', meta.ended ? { title: `${meta.messages} 条消息 · ${meta.ended.long}` } : {}, meta.ended?.short || `${meta.messages} 条消息`),
    updated ? h('span.ahp-row-dot', '·') : null, updated,
    h('span.ahp-ws', { title: meta.workspace }, meta.workspace)));
}

function rowKeydown(e, node, s, recordOptions) {
  if (e.target.closest('button')) return;
  const all = [...listEl.querySelectorAll('.ahp-row')];
  const i = all.indexOf(node);
  const go = (n) => { e.preventDefault(); all[n]?.focus(); };
  if (e.key === 'ArrowDown') go(Math.min(all.length - 1, i + 1));
  else if (e.key === 'ArrowUp') go(Math.max(0, i - 1));
  else if (e.key === 'Home') go(0);
  else if (e.key === 'End') go(all.length - 1);
  else if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); openRecord(s, recordOptions); }
  else if (e.key === 'ContextMenu' || (e.shiftKey && e.key === 'F10')) { e.preventDefault(); showMore(s, node); }
}

function groupKey(group) {
  return `group:${currentHost()}:${group.key}`;
}

function groupHeader(group) {
  const key = groupKey(group);
  const open = !collapsed.has(key);
  return h('button.ahp-group', {
    key, type: 'button', 'aria-expanded': String(open), dataset: { group: group.key }, title: group.label,
    onclick: () => {
      if (open) collapsed.add(key); else collapsed.delete(key);
      paint();
      listEl.querySelector(`.ahp-group[data-group="${CSS.escape(group.key)}"]`)?.focus();
    },
  }, icon(open ? 'chevronDown' : 'chevron'), h('span.ahp-group-name', group.label), h('span.ahp-group-count', String(group.rows.length)));
}

function emptyNode() {
  const state = historyEmpty({ loading, error, q: filters.q, body: filters.body, hiddenEmpty: filters.hideEmpty, end: filters.end });
  const retryLabel = searchSetup === 'managed' ? '去整页安装' : searchSetup === 'local' ? '重新检测' : '重试';
  const action = state.kind === 'error'
    ? h('button.btn.sm', { type: 'button', onclick: retry }, retryLabel)
    : state.kind === 'empty' && filters.q
      ? h('button.btn.sm', { type: 'button', onclick: () => { searchEl.value = ''; filters.q = ''; reload(); searchEl.focus(); } }, '清除搜索')
      : state.kind === 'empty' && filters.hideEmpty
        ? h('button.btn.sm', { type: 'button', onclick: () => { filters.hideEmpty = false; reload(); } }, '显示空会话')
        : null;
  return h('div.ahp-empty', { role: state.kind === 'error' ? 'alert' : 'status' },
    h('div.ahp-empty-title', state.title), state.hint ? h('p.hint', state.hint) : null, action);
}

function paintRows() {
  if (!listEl) return;
  const sorted = sortHistoryRows(rows, sort);
  const nodes = [];
  if (sort === 'ended') {
    // Grouping by project would move older rows ahead of other projects.
    // Keep the server's global page order and the existing per-row location.
    for (const s of sorted) nodes.push(rowNode(s));
  } else {
    for (const group of groupHistoryRows(sorted)) {
      nodes.push(groupHeader(group));
      if (collapsed.has(groupKey(group))) continue;
      for (const s of group.rows) nodes.push(rowNode(s));
    }
  }
  if (!sorted.length) nodes.push(emptyNode());
  // Keep the row or action the keyboard is on while a scan or title refresh
  // updates the list; h/morph also installs the current session's handlers.
  morph(listEl, nodes);
}

function paintLive() {
  if (!countEl) return;
  countEl.textContent = historyCountText({
    shown: rows.length, total, loading: loading && !rows.length,
    end: filters.end,
    scanning: !!scan?.scanning, scanned: scan?.scanned || 0, scanTotal: scan?.total || 0,
  });
  if (moreEl) {
    moreEl.hidden = !nextOffset;
    moreEl.disabled = loading;
  }
  refreshBtn.disabled = loading;
  bannerEl.hidden = !(error && rows.length);
  bannerEl.textContent = error && rows.length ? error : '';
  listEl.setAttribute('aria-busy', String(loading));
}

function paintControls() {
  for (const [id, button] of scopeButtons) {
    const enabled = id === 'all' || availability()[id];
    button.disabled = !enabled;
    button.setAttribute('aria-pressed', String(currentScope() === id));
    button.title = enabled ? '' : id === 'workspace' ? '当前主机没有聚焦的工作区' : '当前工作区不属于项目';
  }
  paintLive();
}

function paint() {
  paintControls();
  paintRows();
}

// ---------- actions ----------

function chosen(s) {
  const host = arguments[1] ?? currentHost();
  return picked.get(`${host}\0${vaultKey(s)}`) ?? s.profile ?? '';
}

async function chooseProfile(s, host = currentHost()) {
  const known = chosen(s, host);
  if (known) return known;
  const list = host === currentHost() && profiles.length ? profiles : await profilesFor(host);
  if (host === currentHost()) profiles = list;
  if (host !== currentHost() || (typeof visible === 'function' && !visible())) return '';
  const choice = sessionCliChoice(list, s, cliLabel);
  const usable = choice.options.filter((o) => !o.disabled);
  if (usable.length === 1) return usable[0].value;
  if (!usable.length) { toast('没有可用于续接这个会话的 CLI，请先在设置里添加', 'warn'); return ''; }
  const select = h('select.text', { 'aria-label': '续接使用的 CLI' }, usable.map((o) => h('option', { value: o.value }, o.label)));
  const answer = await modal({
    title: '用哪个 CLI 续接这个会话？', center: true,
    body: h('div', h('p.hint', '这条会话没有记录原来用的 CLI。'), select),
    buttons: [{ label: '取消', value: null }, { label: '续接', value: 'resume', primary: true }],
  });
  if (answer !== 'resume' || !select.value || host !== currentHost() || (typeof visible === 'function' && !visible())) return '';
  picked.set(`${host}\0${vaultKey(s)}`, select.value);
  return select.value;
}

async function resumeSession(s, drop = null, host = currentHost()) {
  if (s.empty) { toast('空会话没有可续接的内容', 'warn'); return; }
  const profile = await chooseProfile(s, host);
  if (!profile) return;
  const onActiveHost = typeof activeHostID === 'function' ? host === activeHostID() : hostIsActive();
  const targetWS = onActiveHost && app.wsId ? app.wsId : s.ws;
  const target = vaultResumeTarget(s, targetWS, true);
  if (!target?.ws) { toast('这个会话没有归属工作区，无法续接', 'warn'); return; }
  const explicit = picked.has(`${host}\0${vaultKey(s)}`);
  bus.emit('session-launch', {
    hostID: host, session: { ...s, context: target.context }, mode: 'resume', profile: explicit ? profile : '',
    ...(!explicit && !s.profile ? { autoProfile: profile } : {}),
    newTab: true, ws: target.ws, ...(drop ? { drop } : {}),
  });
}

function showLocation(detail, kind, host = currentHost()) {
  apiFor(host).sessionLocation(detail.id, detail.engine, kind, detail.source).then((v) => {
    if (host !== currentHost() || (typeof visible === 'function' && !visible())) return;
    modal({
      title: kind === 'log' ? '日志所在文件夹' : '工作目录',
      body: h('div', h('p.ahp-location-path', v.path),
        h('div', { class: 'ahp-location' }, ...(v.items || []).map((item) => h('div', { class: item.selected ? 'selected' : '' }, `${item.dir ? '▸ ' : ''}${item.name}${item.selected ? ' ← 当前日志' : ''}`))),
        v.truncated ? h('p.hint', '当前目录仅显示前 200 项') : null,
        h('button.btn', { type: 'button', onclick: () => copyText(v.path) }, '复制文件夹路径')),
      buttons: [{ label: '关闭', value: null }],
    });
  }).catch((e) => { if (host === currentHost() && (typeof visible !== 'function' || visible())) toastError('读取位置失败：', e); });
}

async function removeSession(s, host) {
  const current = () => host === currentHost() && s.source && rows.some(row => sameFavorite(row, s));
  if (!current()) { if (host === currentHost()) toast('会话来源已变化，请刷新后重新确认删除', 'warn'); return; }
  const meta = historyRowMeta(s);
  const label = [...historyTitle(s)].slice(0, 80).join('') + (historyTitle(s).length > 80 ? '…' : '');
  const yes = await confirmDialog('移入回收站？', `将把「${label}」的本地原始日志移入 Argo 回收站，7 天内可恢复；期间 ${meta.name} CLI 也无法恢复这个会话。`, { ok: '移入回收站', danger: true });
  if (!yes) return;
  if (!current()) { if (host === currentHost()) toast('会话来源已变化，请刷新后重新确认删除', 'warn'); return; }
  try {
    const result = await apiFor(host).deleteSession(s.id, s.engine, s.source);
    if (host !== currentHost()) return;
    rows = rows.filter((row) => vaultKey(row) !== vaultKey(s));
    total = Math.max(0, total - 1);
    paint();
    toast('会话已移入 Argo 回收站（7 天内可撤销）', '', { action: { label: '撤销', run: async () => {
      try {
        await apiFor(host).restoreSession(result.trash);
        if (host === currentHost()) { toast('已恢复本地会话'); await reload(); }
      } catch (e) {
        if (host === currentHost()) toastError('撤销失败：', e);
      }
    } } });
    await load({ offset: 0, refresh: true });
  } catch (e) {
    if (host === currentHost()) toastError('移入回收站失败：', e);
  }
}

async function showMore(s, row) {
  const host = currentHost();
  const recordOptions = { hostID: host, query: resultQuery };
  let detail;
  try {
    detail = await apiFor(host).sessionDetails(s.id, s.engine, chosen(s, host), undefined, s.source);
  } catch (e) {
    if (host === currentHost() && (typeof visible !== 'function' || visible())) toastError('读取会话详情失败：', e);
    return;
  }
  if (host !== currentHost() || (typeof visible === 'function' && !visible()) || row?.isConnected === false) return;
  if (!sameFavorite(s, detail) || !rows.some(row => sameFavorite(row, s))) { toast('会话来源已变化，请刷新后重新选择', 'warn'); return; }
  const rect = row.getBoundingClientRect();
  const profile = chosen(s, host) || s.profile || '';
  const items = [
    { label: '查看记录', disabled: !s.ws, onClick: () => openRecord(s, recordOptions) },
    { label: '复制 Session ID', onClick: () => copyText(s.id) },
    detail.resumeCommand ? { label: '复制恢复命令', title: detail.resumeError || '', onClick: () => copyText(detail.resumeCommand) } : null,
    { label: '复制日志路径', onClick: () => copyText(detail.logPath) },
    { label: '显示日志位置', onClick: () => showLocation(detail, 'log', host) },
    { label: '打开工作目录', disabled: !detail.cwd, onClick: () => showLocation(detail, 'cwd', host) },
    '-',
    { label: '跳到工作区', disabled: !s.ws, onClick: () => bus.emit('open-in-workspace', { hostID: host, ws: s.ws, ctx: s.context }) },
    { label: '分叉', disabled: !s.ws || s.empty || !profile, onClick: () => bus.emit('session-launch', { hostID: host, session: s, mode: 'fork', profile, ws: s.ws }) },
    '-',
    { label: '移入回收站…', danger: true, disabled: !detail.deletable, title: detail.deleteBlockedReason || '', onClick: () => void removeSession(s, host) },
  ].filter(Boolean);
  contextMenu(rect.left, rect.bottom, items, { label: '会话操作' });
}

// ---------- UI ----------

function scopeSwitch() {
  const wrap = h('div.ahp-scope', { role: 'group', 'aria-label': '会话范围' });
  scopeButtons = new Map();
  for (const [id, label] of [['workspace', '工作区'], ['project', '项目'], ['all', '全部']]) {
    const button = h('button.ahp-scope-btn', {
      type: 'button', 'aria-pressed': String(id === currentScope()),
      onclick: () => { if (scope === id && currentScope() === id) return; scope = id; reload(); paintControls(); },
    }, label);
    scopeButtons.set(id, button);
    wrap.append(button);
  }
  return wrap;
}

function sortMenu(anchor) {
  if (filters.end) return;
  const rect = anchor.getBoundingClientRect();
  contextMenu(rect.left, rect.bottom, Object.entries(SORT_LABELS).map(([id, label]) => ({
    label, checked: sort === id, checkbox: true,
    onClick: () => { sort = id; sortBtn.replaceChildren(label, icon('chevronDown')); paint(); },
  })), { anchor, label: '排序' });
}

function filterMenu(anchor) {
  const items = () => [
    { label: '隐藏空会话', checked: filters.hideEmpty, checkbox: true, keep: true, onClick: () => { filters.hideEmpty = !filters.hideEmpty; menu._setItems(items()); reload(); } },
    { label: '只看我开的', checked: filters.who === 'mine', checkbox: true, keep: true, onClick: () => { filters.who = filters.who === 'mine' ? '' : 'mine'; menu._setItems(items()); reload(); } },
    '-',
    ...[['', '全部结束状态'], ['any', '已结束'], ['exit', '正常退出（exit 0）']].map(([end, label]) => ({
      label, checked: filters.end === end, checkbox: true, keep: true,
      onClick: () => {
        if (filters.end === end) return;
        filters.end = end;
        sort = end ? 'ended' : 'updated';
        sortBtn.disabled = !!end;
        sortBtn.title = end ? '按结束时间排序' : '排序方式';
        sortBtn.replaceChildren(end ? '结束时间' : SORT_LABELS[sort], icon('chevronDown'));
        menu._setItems(items()); reload();
      },
    })),
  ];
  const rect = anchor.getBoundingClientRect();
  const menu = contextMenu(rect.left, rect.bottom, items(), { anchor, label: '筛选' });
}

function searchRow() {
  const searchIme = typeof createImeGuard === 'function' ? createImeGuard() : null;
  searchEl = h('input.text.ahp-search', {
    type: 'search', placeholder: '搜索会话', 'aria-label': '搜索会话', spellcheck: 'false',
    oninput: () => {
      filters.q = searchEl.value;
      clearTimeout(searchTimer);
      searchTimer = setTimeout(reload, 200);
    },
    onkeydown: (e) => {
      if ((typeof isImeOwned === 'function' && isImeOwned(e)) || searchIme?.ownsKeyDown(e)) {
        if (e.key === 'Escape') e.stopPropagation?.();
        return;
      }
      if (e.key === 'Escape' && (searchEl.value || filters.q)) {
        e.preventDefault?.();
        e.stopPropagation?.();
        clearTimeout(searchTimer);
        searchEl.value = '';
        filters.q = '';
        reload();
      }
    },
  });
  if (searchIme && typeof bindImeGuard === 'function') bindImeGuard(searchEl, searchIme);
  bodyBtn = h('button.ahp-body-btn', {
    type: 'button', 'aria-pressed': String(filters.body), title: '搜索对话正文（更慢）',
    onclick: () => { filters.body = !filters.body; bodyBtn.setAttribute('aria-pressed', String(filters.body)); reload(); },
  }, '正文');
  return h('div.ahp-search-row', searchEl, bodyBtn);
}

function build() {
  scopeButtons = new Map();
  hostSel = h('select.ahp-host', { 'aria-label': '选择主机', onchange: () => {
    panelHost = hostSel.value; hostPinned = true;
    profiles = cachedProfiles(panelHost) || [];
    refreshProfilesSoon();
    rows = []; total = 0; nextOffset = 0; loadedOffset = 0; error = '';
    scan = {}; rowScan = {}; resultQuery = ''; searchSetup = '';
    replacementPending = false;
    reload(); paintControls();
  } });
  const filterBtn = h('button.icon-btn.ahp-icon', { type: 'button', title: '筛选', 'aria-label': '筛选会话', onclick: () => filterMenu(filterBtn) }, icon('filter'));
  refreshBtn = h('button.icon-btn.ahp-icon', { type: 'button', title: '刷新会话历史', 'aria-label': '刷新会话历史', onclick: () => load({ offset: 0, refresh: true }) }, icon('refresh'));
  const manage = h('button.ahp-manage', { type: 'button', title: '打开整页的会话库：回收站、批量清理等', onclick: () => bus.emit('run', 'sessionLibraryManage') }, '在整页中管理');
  const head = h('header.ahp-head',
    manage,
    h('div.ahp-head-acts', hostSel, filterBtn, refreshBtn));

  searchEl = null; bodyBtn = null;
  const search = searchRow();

  countEl = h('span.ahp-count', { role: 'status', 'aria-live': 'polite' });
  sortBtn = h('button.ahp-sort', { type: 'button', 'aria-haspopup': 'menu', 'aria-label': '排序', title: '排序方式', onclick: () => sortMenu(sortBtn) },
    SORT_LABELS[sort], icon('chevronDown'));
  favoritesBtn = h('button.ahp-favorites', { type: 'button', 'aria-pressed': String(filters.favorites), onclick: () => {
    filters.favorites = !filters.favorites; favoritesBtn.setAttribute('aria-pressed', String(filters.favorites)); reload();
  } }, '仅看收藏');
  const countRow = h('div.ahp-count-row', countEl, favoritesBtn, sortBtn);
  bannerEl = h('div.ahp-banner', { role: 'alert', hidden: true });
  listEl = h('div.ahp-list', { role: 'list', 'aria-label': '历史会话', tabindex: '-1' });
  moreEl = h('button.btn.sm.ahp-more', { type: 'button', hidden: true, onclick: () => load({ offset: nextOffset, append: true }) }, '显示更多会话');

  const el = h('section.ahp', { 'aria-label': '智能体会话历史' },
    head, scopeSwitch(), search, countRow, bannerEl,
    h('div.ahp-body', listEl), h('footer.ahp-foot', moreEl));
  return el;
}

// ---------- lifecycle ----------

function show(options) {
  if (options !== undefined) pendingOpen = options;
  const opts = pendingOpen || {};
  pendingOpen = null;
  closeExternal();
  if (opts.external) {
    root.hidden = true;
    setActive(true);
    suspendRead();
    external = externalSessionsPanel(() => show());
    root.after(external.group);
    external.sync();
    return;
  }
  if (opts.query !== undefined) { searchEl.value = opts.query; filters.q = opts.query; }
  if (opts.engine !== undefined) {
    filters.engine = (opts.engine === 'claude' || opts.engine === 'codex') ? opts.engine : '';
  }
  if (opts.body !== undefined) { filters.body = !!opts.body; bodyBtn.setAttribute('aria-pressed', String(filters.body)); }
  else if (opts.focus) { filters.body = true; bodyBtn.setAttribute('aria-pressed', 'true'); }
  if (opts.focus) searchEl.focus({ preventScroll: true });
  followActiveHost();
  refreshHostChoices();
  setActive(true);
  // These same-scope rows are already mounted. load() clears another source
  // synchronously and paints fresh results when the request completes.
  paintControls();
  reload();
}

function closeExternal() {
  if (!external) return;
  external.close();
  external = null;
  root.hidden = false;
}

function pause() {
  setActive(false);
  closeExternal();
}

function syncPanelMode() {
  if (!mounted) return;
  if (rightPanel() === 'history') {
    if (!active) show();
    else syncPanelVisibility();
  } else {
    pause();
  }
}

// openAgentHistory is what the sidebar, the palette and a search hit call; the
// panel is the normal way into history and the full page is its 「管理」 view.
export function openAgentHistory(options = {}) {
  if (!app.wsId) { toast('先选择一个工作区', 'warn'); return false; }
  pendingOpen = options;
  // A fresh open starts from this window's host; a later files↔history tab
  // switch keeps whatever host the user picked in the panel.
  hostPinned = false;
  setRightPanel('history');
  // setRightPanel emits synchronously; when the mode was already history the
  // listener still fires, so the pending query/focus is applied there.
  return true;
}

export function initAgentHistoryPanel(node) {
  if (mounted) return;
  mounted = true;
  root = build();
  node.append(root);
  refreshHostChoices();
  profiles = cachedProfiles() || [];
  refreshProfilesSoon();
  observeCards(activeHostID(), null, false);
  bus.on('agent-event', (event) => observeTitle(event.hostID || activeHostID(), event.ws, event));
  bus.on('agents', (d) => observeCards(activeHostID(), d?.wsID));
  bus.on('agents-changed', () => {
    for (const agent of app.agents.values()) observeTitle(activeHostID(), agent.ws || app.wsId, agent, { fromCard: true });
  });
  bus.on('agents-host', ({ hostID, wsID }) => observeCards(hostID, wsID));
  bus.on('right-panel', (mode) => { if (mode === 'history') show(); else pause(); });
  bus.on('settings-external', syncPanelMode);
  bus.on('settings-visibility', syncPanelMode);
  bus.on('hosts-removed', (ids = []) => {
    if (!Array.isArray(ids)) return;
    for (const id of ids) {
      const prefix = `${id}\0`;
      for (const k of [...picked.keys()]) if (k.startsWith(prefix)) picked.delete(k);
    }
  });
  bus.on('hosts', () => {
    const before = panelHost;
    refreshHostChoices();
    if (active && (panelHost !== before || followActiveHost())) reload();
  });
  const currentSourceKey = (host = currentHost()) => {
    const query = historyQuery({ ...effectiveFilters(), body: filters.body }, 0);
    const source = { ...query };
    delete source.offset;
    return JSON.stringify([host, source]);
  };
  const onWorkspace = soon(() => {
    if (!active) return;
    followActiveHost();
    refreshHostChoices();
    if ((loadedOnce || loading) && currentSourceKey() === rowQuery) {
      paintControls();
      return;
    }
    reload();
  }, 80);
  bus.on('host', () => {
    closeExternal();
    const changed = followActiveHost();
    refreshHostChoices();
    if (!changed) return;
    profiles = cachedProfiles(currentHost()) || [];
    refreshProfilesSoon();
    suspendRead();
    clearTimeout(searchTimer); searchTimer = 0;
    rows = []; total = 0; nextOffset = 0; loadedOffset = 0; selectedKey = ''; rowQuery = ''; error = '';
    scan = {}; rowScan = {}; resultQuery = ''; searchSetup = '';
    loadedOnce = false; replacementPending = true;
    if (active) {
      if (visible()) {
        loading = true;
        paint();
        loading = false;
      } else {
        listEl?.replaceChildren();
        paintControls();
      }
      onWorkspace();
    }
  });
  bus.on('workspace', () => { closeExternal(); onWorkspace(); });
  const onHostWorkspaces = ({ hostID } = {}) => {
    if (!active) return;
    if (hostID && hostID !== currentHost()) return;
    if (!hostID && !followActiveHost() && currentHost() !== activeHostID()) return;
    reload();
  };
  bus.on('workspace-lists', () => onHostWorkspaces());
  bus.on('workspace-deleted', onHostWorkspaces);
  document.addEventListener('visibilitychange', () => {
    if (active) syncPanelVisibility();
  });
  if (rightPanel() === 'history') active = true;
  panelVisible = !!visible();
  paint();
}

// Synchronize the mounted panel with writes from either history surface.
bus.on('session-favorite', (change) => {
  if (change.hostID !== currentHost()) return;
  for (const row of rows) if (sameFavorite(row, change)) row.favorite = change.favorite;
  generation++; request?.abort();
  if (visible()) reload();
});

bus.on('session-favorite-pending', (identity) => {
  if (identity.hostID === currentHost() && visible()) paintRows();
});
