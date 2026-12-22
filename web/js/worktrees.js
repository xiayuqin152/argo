// Worktree management (docs/api.md v1.44). One on-demand dialog, no permanent
// panel: a compact table of every Git worktree of a Project's repositories,
// filters, safe batch deletion, a confirmation that lists exactly what a
// forced delete loses, and stale-record pruning.
import { h, icon, basename, asset, ensureStylesheet, bus, timeTag, store, morph, memoChildren } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { app, hostFocused, whileRemovingRoots, refreshProjectViews } from './state.js';
import { register } from './commands.js';
import { modal, confirmDialog, toast, toastError, pickFolder } from './ui.js';
import { extendSidebar } from './sidebar.js';
import * as M from './worktrees-model.js';
import * as EM from './worktrees-external-model.js';
import * as PM from './worktree-precheck-model.js';
import { dirsText } from './sparse-model.js';
import { errorLine } from './error-model.js';
import { rootKey, contextRoots, contextLabel } from './contexts.js';
import { storageSlot, LAYOUT_WS } from './host-storage.js';
import { upgradeUi } from './layout-model.js';

const removalPlanCache = new WeakMap();
function removalPlanOf(e) {
  if (!e || typeof e !== 'object') return M.removalPlan(e);
  let plan = removalPlanCache.get(e);
  if (!plan) { plan = M.removalPlan(e); removalPlanCache.set(e, plan); }
  return plan;
}

const entryIds = new WeakMap();
let nextEntryId = 0;
function entryId(e) {
  let id = entryIds.get(e);
  if (id === undefined) { id = ++nextEntryId; entryIds.set(e, id); }
  return id;
}

export function indexPrecheck(precheck) {
  const mergeByPath = new Map();
  const sameFilesByPath = new Map();
  if (Array.isArray(precheck?.merges)) {
    for (let i = 0; i < precheck.merges.length; i++) {
      const m = precheck.merges[i];
      if (!m?.path || mergeByPath.has(m.path)) continue;
      mergeByPath.set(m.path, PM.mergeBadge({ path: m.path }, { merges: [m] }));
    }
  }
  if (Array.isArray(precheck?.sameFiles)) {
    for (let i = 0; i < precheck.sameFiles.length; i++) {
      const w = precheck.sameFiles[i];
      if (!Array.isArray(w?.worktrees)) continue;
      const seen = new Set();
      for (let j = 0; j < w.worktrees.length; j++) {
        const p = w.worktrees[j];
        if (!p || seen.has(p)) continue;
        seen.add(p);
        let bucket = sameFilesByPath.get(p);
        if (!bucket) { bucket = []; sameFilesByPath.set(p, bucket); }
        bucket.push({ file: w.path, worktrees: w.worktrees, others: w.worktrees.filter((x) => x !== p) });
      }
    }
  }
  return { mergeByPath, sameFilesByPath };
}

function projectOptions() {
  return [...(app.projects || []).map((p) => ({ id: p.id, label: p.name })), { id: 'all', label: '全部项目' }];
}

function projectName(id) {
  if (id === 'all') return '全部项目';
  return (app.projects || []).find((p) => p.id === id)?.name || id;
}

let mrSource, draftSource;
export function initWorktreeProtection({ mr, drafts }) {
  mrSource = mr;
  draftSource = drafts;
}

// Browser-owned context is read on demand from the current page and the saved
// layouts of this host. MR badges are the sidebar's already-read cache: opening
// cleanup never triggers a remote request or a directory scan.
function localProtection(hostID = activeHostID()) {
  const focused = hostFocused(hostID);
  const drafts = draftSource ? draftSource(hostID) : [];
  const layouts = focused ? (app.workspaces || []).map((ws) => {
    if (ws.id === app.wsId) return { ws, ui: app.ui };
    const raw = store.peek(storageSlot(LAYOUT_WS, hostID, ws.id), null);
    if (!raw) return null;
    const upgraded = upgradeUi(raw);
    return upgraded && !upgraded.newer ? { ws, ui: upgraded.value } : null;
  }).filter(Boolean) : [];
  const terminalByPath = new Map();
  for (const { ws, ui } of layouts) {
    for (const [key, c] of Object.entries(ui.contexts || {})) {
      if (!Array.isArray(c?.tabs) || !c.tabs.length) continue;
      const roots = contextRoots(ws, key);
      if (!roots.length) continue;
      const tabs = c.tabs;
      const current = ui.ctx === key && c.active;
      const item = {
        label: `${contextLabel(ws, key).name || key} · ${tabs.length} 个标签${c.active ? `（${c.active}）` : ''}${current ? ' · 当前上下文' : ''}`,
        stamp: JSON.stringify([ws.id, key, c.active, tabs.map((t) => [t.id, t.tree, t.focus])]),
      };
      for (const p of new Set(roots)) {
        let bucket = terminalByPath.get(p);
        if (!bucket) { bucket = []; terminalByPath.set(p, bucket); }
        bucket.push(item);
      }
    }
  }
  const byLabel = (a, b) => a.label.localeCompare(b.label) || a.stamp.localeCompare(b.stamp);
  const terminalReasonByPath = new Map();
  for (const [p, items] of terminalByPath) {
    items.sort(byLabel);
    terminalReasonByPath.set(p, { kind: 'context', label: `最近打开的 ${items.length} 个工作区上下文`, items });
  }
  return (path) => {
    const info = focused && mrSource?.available?.() ? mrSource.info(path) : null;
    const mrReason = info?.mr ? M.mrKeepReason(info.mr) : null;
    const termReason = terminalReasonByPath.get(path);
    const reasons = [mrReason, termReason].filter(Boolean);
    const items = drafts.filter(d => d.path.startsWith(path + '/'))
      .map(d => ({ label: d.path.slice(path.length + 1), stamp: d.version }));
    if (items.length) reasons.push({ kind: 'editor', label: `${items.length} 个未保存的文件`, items });
    return { reasons, stamp: JSON.stringify(reasons) };
  };
}

function enrichEntry(entry, protect = localProtection()) {
  const local = protect(entry.path);
  const server = entry._serverKeepReasons || (Array.isArray(entry.keepReasons) ? entry.keepReasons : []);
  const seen = new Set();
  const keepReasons = [...server, ...local.reasons].filter((r) => {
    const key = JSON.stringify([r.kind, r.label, (r.items || []).map((x) => x.label)]);
    if (seen.has(key)) return false;
    seen.add(key);
    return true;
  });
  return { ...entry, _serverKeepReasons: server, keepReasons, _protectionStamp: local.stamp };
}

function localChanged(entry, protect = localProtection()) {
  return typeof entry._protectionStamp === 'string' && protect(entry.path).stamp !== entry._protectionStamp;
}

// `filter` opens on one of M.FILTERS (the monitor's 「清理工作区」 opens
// 「陈旧可删」, U166); anything else is 「全部」.
export async function openWorktrees({ projectId, filter } = {}) {
  ensureStylesheet('worktrees', asset('/css/worktrees.css'));
  if (!app.projects?.length) { toast('先添加一个项目', 'warn'); return false; }
  const state = {
    project: projectId || app.ws?.projectId || app.projects[0].id,
    filter: M.FILTERS.some((f) => f.id === filter) ? filter : 'all',
    q: '',
    sort: 'path',
    collapsed: new Set(), // repository paths whose rows are folded
    list: null,
    external: [],
    scanRoots: [],
    loading: false,
    error: '',
    precheck: null,
    mergeByPath: new Map(),
    sameFilesByPath: new Map(),
    precheckRev: 0,
    precheckBase: '',
    precheckError: '',
    // seq identifies the newest load round; a response from an older round (a
    // slow request that lost a project switch or a refresh) is discarded.
    // Rounds do NOT abort each other: cancelling a manual refresh because a
    // background watch refresh started would leave the user's action without
    // an answer. AbortController is used only to cancel everything when the
    // dialog closes. controllers tracks the in-flight requests for that.
    seq: 0,
    closed: false,
    controllers: new Set(),
    // hostID is the host this dialog belongs to. A response from another host
    // (the page switched while the dialog stayed open) must not paint here.
    hostID: activeHostID(),
    // manualSeq/manualInFlight are the visible ownership of an explicit
    // refresh or project switch. A background round waits for the manual
    // round's list and precheck to settle; it never takes over its seq.
    manualSeq: 0,
    manualInFlight: false,
    // A response that must not repaint the table yet (the user is operating
    // on it, or a nested confirmation is open) leaves its data in state and
    // schedules one deferred paint. The timer only re-checks local
    // conditions; it never issues another request.
    pendingPaint: null,
    paintTimer: 0,
    // lastInteraction is the last pointer/keyboard activity inside the
    // dialog. A background watch refresh is held off until the user has been
    // idle for a quiet window, so an automatic repaint cannot replace a row
    // (and its buttons) while the user is operating on it. pointerDown stays
    // true until the release: a held button is still an active gesture even
    // when no new event has arrived for a while.
    lastInteraction: 0,
    pointerDown: false,
  };
  const QUIET_MS = 1000;
  // The dialog belongs to the host it was opened on: its list and every delete
  // after a confirmation go there even when the page shows another host by
  // then (S9).
  const dialogApi = apiFor(state.hostID);
  const summary = h('div.wt-summary', { role: 'status', 'aria-live': 'polite' });
  const errBox = h('div.error-text', { role: 'alert' });
  // The project, sort and filter controls steer the list and the in-row
  // actions confirm in their own dialogs: closing this one loses nothing
  // (FT54-01 must not ask 「放弃已填的内容？」 here).
  const bodyEl = h('div.wt-body', { dataset: { draft: 'off' } });
  const listEl = h('div.wt-list', { role: 'group', 'aria-label': '工作树列表' });
  const filters = h('div.wt-filters', { role: 'group', 'aria-label': '筛选工作树' });
  const project = h('select.text.wt-project', { id: 'wt-project', 'aria-label': '项目' },
    projectOptions().map((p) => h('option', { value: p.id }, p.label)));
  project.value = state.project;
  const deleteBranch = h('input', { type: 'checkbox', id: 'wt-delete-branch' });
  const safeBtn = h('button.btn.sm.primary', { type: 'button', disabled: true, onclick: () => safeRemove() }, '删除可安全删除的');
  const pruneBtn = h('button.btn.sm', { type: 'button', disabled: true, onclick: () => prune() }, '清理失效记录');
  const search = h('input.text.wt-search', {
    type: 'search', id: 'wt-search', placeholder: '搜索仓库、路径或分支', 'aria-label': '搜索工作树', spellcheck: 'false',
    oninput: () => { state.q = search.value; paint(); },
  });
  const sort = h('select.text.wt-sort', { id: 'wt-sort', 'aria-label': '排序', onchange: () => { state.sort = sort.value; paint(); } },
    M.SORTS.map((x) => h('option', { value: x.id }, x.label)));
  const refreshBtn = h('button.icon-btn', { type: 'button', title: '刷新', 'aria-label': '刷新工作树列表', onclick: () => load() }, icon('refresh'));

  const deleteBranchRow = h('label.wt-check', { for: 'wt-delete-branch' }, deleteBranch, '同时删除已合入的分支（默认关，只删已合入的）');

  const th = (t, cls) => h('th', { scope: 'col', class: cls }, t);
  const mainCaption = h('caption.sr-only', `工作树 · ${projectName(state.project)}`);
  const mainTbody = h('tbody');
  const mainTable = h('table.wt-table',
    mainCaption,
    h('thead', h('tr', th('工作树'), th('状态'), th('端口段 / 初始化', 'wt-setup-col'), th('已跟踪/未跟踪', 'wt-col-changes'), th('相对 base', 'wt-col-relative'), th('合并预检', 'wt-col-precheck'), th('大小', 'wt-col-size'), th('最后提交', 'wt-col-time'), th('关联', 'wt-assoc-col'), th('操作'))),
    mainTbody);
  const mainScroll = h('div.wt-scroll', mainTable);

  function paintFilters(counts = M.counts(state.list || [])) {
    filters.replaceChildren(...M.FILTERS.map((f) => {
      const n = f.id === 'all' ? counts.total
        : f.id === 'rescued' ? (state.rescued || []).length
          : f.id === 'external' ? (state.external || []).length
            : counts[f.id];
      return h('button.btn.sm.wt-filter' + (state.filter === f.id ? '.on' : ''), {
        type: 'button', 'aria-pressed': String(state.filter === f.id), title: f.title || null, dataset: { filter: f.id },
        onclick: () => { state.filter = f.id; paint(); },
      }, `${f.label} ${n}`);
    }));
  }

  function setupStateText(e) {
    switch (e.setupState) {
      case 'pending': case 'running': return '初始化中';
      case 'failed': return '初始化失败';
      case 'unknown': return '初始化状态未知';
      case 'succeeded': return '初始化完成';
      default: return '';
    }
  }

  function setupCell(e) {
    const state = setupStateText(e);
    const running = e.setupState === 'pending' || e.setupState === 'running';
    return h('td.wt-setup-cell',
      e.portRange ? h('code.wt-port', { title: `ARGO_PORT=${String(e.portRange).split('-')[0]}` }, String(e.portRange).replace('-', '–')) : h('span.hint', '—'),
      state && e.setupState !== 'succeeded' ? h('span.wt-badge.' + (e.setupState === 'failed' || e.setupState === 'unknown' ? 'warn' : 'dim'), state) : null,
      e.setupState === 'failed' ? h('button.btn.sm.wt-retry', {
        type: 'button', title: '重新运行这个工作树的初始化命令',
        onclick: () => retrySetup(e),
      }, '重试初始化') : null);
  }

  const retrying = new Set();
  async function retrySetup(e) {
    // The dialog belongs to the host it was opened on; a long poll must not
    // start talking to another host after a switch (L7 / S9).
    if (retrying.has(e.path)) return;
    retrying.add(e.path);
    const hostID = state.hostID;
    const hostApi = dialogApi;
    const ctl = new AbortController();
    state.controllers.add(ctl);
    try {
      await hostApi.runWorktreeSetup(e.path);
      toast('正在重试初始化…');
      // Show 初始化中 immediately, then refresh when it reaches a terminal state.
      const t0 = Date.now();
      while (Date.now() - t0 < 15 * 60 * 1000) {
        await new Promise((r) => {
          const timer = setTimeout(r, 800);
          ctl.signal.addEventListener('abort', () => { clearTimeout(timer); r(); }, { once: true });
        });
        if (state.closed || ctl.signal.aborted || !hostFocused(hostID)) return;
        if (typeof document !== 'undefined' && document.hidden) continue;
        const st = await hostApi.worktreeSetupStatus(e.path).catch(() => null);
        if (!st || state.closed || ctl.signal.aborted) break;
        if (st.state === 'succeeded' || st.state === 'failed' || st.state === 'none' || st.state === 'unknown') {
          toast(st.state === 'succeeded' ? '初始化完成' : st.state === 'failed' ? '初始化失败：' + (st.error || '见日志') : st.state === 'unknown' ? st.error || '初始化状态未知' : '没有初始化记录', st.state === 'succeeded' ? '' : 'err');
          break;
        }
      }
      if (!state.closed && !ctl.signal.aborted && hostFocused(hostID)) load();
    } catch (err) { toastError('重试初始化失败：', err); }
    finally {
      state.controllers.delete(ctl);
      retrying.delete(e.path);
    }
  }

  function archiveDetail(err) {
    const d = err?.body?.archive;
    return d && d.kind === 'archive' ? d : null;
  }

  function showArchiveFailures(items) {
    const rows = items.filter((x) => x.archive).map((x) => h('div.wt-archive-item',
      h('p', h('code', x.path)),
      h('p', `失败命令：${x.archive.command || '—'}`),
      x.archive.exitCode !== undefined && x.archive.exitCode !== null ? h('p', `退出码：${x.archive.exitCode}`) : null,
      h('pre.wt-archive-log', x.archive.logTail || '（没有日志）')));
    return modal({
      title: items.length > 1 ? '归档命令失败，工作树未删除' : '归档命令失败，工作树未删除',
      center: true,
      body: h('div.wt-confirm', h('p.hint', '归档命令成功后才会删除；现在工作树与端口段都保留。'), ...rows),
      buttons: [{ label: '知道了', value: true, primary: true }],
    });
  }

  function setPrecheck(precheck, error = '') {
    state.precheck = precheck;
    state.precheckError = error;
    const indexed = indexPrecheck(precheck);
    state.mergeByPath = indexed.mergeByPath;
    state.sameFilesByPath = indexed.sameFilesByPath;
    state.precheckRev++;
  }

  function actionCell(e, plan = removalPlanOf(e)) {
    if (e.main) return h('span.hint', '保留');
    if (M.isInvalid(e)) return h('span.hint', '先清理');
    if (e.running || M.agentOccupants(e).length) return h('span.hint', { title: plan.blocked }, '先停止运行');
    if (e.locked) return h('span.hint', { title: plan.blocked }, '先解锁');
    if (plan.blocked) return h('span.hint', { title: plan.blocked }, plan.blocked.split('，')[0]);
    if (e.safe && !plan.protected) return h('button.btn.sm', { type: 'button', 'aria-label': `删除 ${e.path}`, onclick: () => removeOne(e, false) }, '删除');
    return h('button.btn.sm' + (plan.force ? '.danger' : ''), { type: 'button', 'aria-label': `${plan.force ? '强制删除' : '复核删除'} ${e.path}`, onclick: () => forceDialog(e) }, plan.force ? '强制删除…' : '复核删除…');
  }

  function precheckCell(e) {
    const badge = e?.path ? (state.mergeByPath.get(e.path) || null) : null;
    if (!badge) return h('span.hint', '—');
    return h('span.wt-badge.' + (badge.tone || 'dim'), { title: badge.title }, badge.text);
  }

  function sameFileLine(e) {
    const hints = (e?.path && state.sameFilesByPath.get(e.path)) || [];
    if (!hints.length) return null;
    const shown = hints.slice(0, 3).map((x) => {
      const names = x.others.map((p) => basename(p)).join('、');
      return `${x.file}（与 ${names} 同改）`;
    });
    const more = hints.length > shown.length ? ` 等 ${hints.length} 个文件` : '';
    return h('div.wt-reasons.wt-samefile', { title: hints.map((x) => `${x.file}：${x.worktrees.join('、')}`).join('\n') }, shown.join('；') + more);
  }

  function row(e, existingRows, timeBucket) {
    const rowKey = 'row:' + e.path;
    const tr = h('tr' + (e.main ? '.main' : '') + (M.isInvalid(e) ? '.invalid' : ''), { key: rowKey, dataset: { path: e.path } });
    const sig = `${entryId(e)}|${state.filter === 'mergedDirty' ? 1 : 0}|${state.project === 'all' ? 1 : 0}|${state.precheckRev}|${timeBucket}`;
    return memoChildren(tr, existingRows?.get(rowKey), sig, () => {
      const plan = removalPlanOf(e);
      const pathCell = h('td.wt-path-cell',
        h('div.wt-path', { title: e.path },
          icon('worktree'),
          h('span.wt-repo', e.repoName || basename(e.repo || '')),
          state.project === 'all' && e.projectNames?.length ? h('span.wt-proj', e.projectNames.join('、')) : null,
          h('span.wt-name', e.main ? '主检出' : basename(e.path)),
          e.branch ? h('span.wt-branch', { title: '分支' }, icon('branch'), e.branch) : null),
        plan.reasons.length ? h('div.wt-reasons', plan.reasons.join(' · ')) : null,
        sameFileLine(e),
        // Review preset: name the changed files right in the row.
        state.filter === 'mergedDirty' && plan.files.length
          ? h('div.wt-reasons.wt-review-files', { title: plan.files.join('\n') }, plan.files.slice(0, 4).join('、') + (plan.files.length > 4 || plan.filesMore ? ' …' : ''))
          : null,
        M.hasIgnored(e) ? h('div.wt-reasons.wt-ignored', M.ignoredText(e)) : null,
        // Processes outside Argo working here: a hand-typed CLI, a script,
        // another terminal multiplexer. Agents refuse deletion; others ask for
        // an explicit confirmation.
        e.occupants?.length ? h('div.wt-occupants', { 'aria-label': '占用者' }, e.occupants.map((o) => h('span.wt-occupant' + (o.agent ? '.agent' : ''),
          { title: o.agent ? '这是 Agent CLI，删除前要先停止它' : null }, M.occupantText(o)))) : null,
        e.occupantsUnknown ? h('div.wt-reasons.wt-occupants-unknown', '无法判断是否有其他进程占用') : null,
        // A partial checkout names its directory set; the files outside it are
        // not on disk and are never counted as changes above.
        e.sparse?.length ? h('div.wt-reasons.wt-sparse', { title: e.sparse.join('\n') }, `部分检出：${dirsText(e.sparse)}`) : null);
      const tone = M.statusTone(e);
      return [
        pathCell,
        h('td', h(tone ? `span.wt-badge.${tone}` : 'span.wt-badge', M.statusText(e))),
        setupCell(e),
        h('td.num.wt-col-changes', { title: M.changeText(e) }, M.isInvalid(e) ? '—' : `${e.tracked || 0} / ${e.untracked || 0}`),
        h('td.num.wt-col-relative', { title: e.mergeNote || `基准 ${e.base || '—'}` }, M.relativeBase(e)),
        h('td.wt-col-precheck', precheckCell(e)),
        h('td.num.wt-col-size', e.sizeBytes === null || e.sizeBytes === undefined ? h('span', { title: e.sizeNote || '未计算' }, '—') : M.humanSize(e.sizeBytes)),
        h('td.wt-col-time', timeTag(e.lastCommit, { kind: 'rel' }) || '—'),
        h('td.wt-assoc', { title: M.associationText(e) }, M.associationText(e)),
        h('td.wt-actions', actionCell(e, plan)),
      ];
    });
  }

  const precheckSummaryEl = h('span.wt-precheck-summary', { role: 'status' });
  // Visible, not only a tooltip: a precheck warning means the same-file set
  // below is incomplete. The detail stays in the title so the toolbar keeps
  // one compact line.
  const precheckWarningEl = h('span.wt-precheck-warning', { role: 'status' });

  function paintPrecheckSummary() {
    if (state.precheckError) {
      precheckSummaryEl.textContent = '合并预检读取失败：' + state.precheckError;
      precheckSummaryEl.className = 'wt-precheck-summary warn';
      precheckWarningEl.textContent = '';
      precheckWarningEl.title = '';
      precheckWarningEl.hidden = true;
      return;
    }
    if (!state.precheck) {
      precheckSummaryEl.textContent = '';
      precheckWarningEl.textContent = '';
      precheckWarningEl.title = '';
      precheckWarningEl.hidden = true;
      return;
    }
    precheckSummaryEl.textContent = PM.precheckSummary(state.precheck);
    const conflicts = (state.precheck.merges || []).some((m) => !m.clean && !m.error && m.supported);
    precheckSummaryEl.className = 'wt-precheck-summary' + (conflicts ? ' warn' : ' ok');
    const warnings = Array.isArray(state.precheck.warnings) ? state.precheck.warnings : [];
    precheckWarningEl.textContent = warnings.length ? `预检不完整 ${warnings.length} 项` : '';
    precheckWarningEl.title = warnings.join('\n');
    precheckWarningEl.hidden = !warnings.length;
  }

  function paint() {
    // A user action or a deferred commit that is now allowed paints the
    // current state; any older pending commit paint is superseded.
    clearPendingPaint();
    const all = state.list || [];
    const counts = M.counts(all);
    paintFilters(counts);
    paintPrecheckSummary();
    errBox.textContent = state.error;
    const isExternalView = state.filter === 'external';
    summary.textContent = state.loading ? '正在读取…'
      : isExternalView ? EM.extSummary(state.external, state.scanRoots)
        : `共 ${counts.total} 个 · 可安全删除 ${counts.safe} 个 · 有改动 ${counts.dirty} 个 · 失效 ${counts.invalid} 个`;
    summary.title = [...(state.warnings || []), ...(state.repos || []).filter((r) => r.error).map((r) => `${r.path}：${r.error}`)].join('\n');
    const batch = M.batchPlan(all, state.filter);
    const ignoredN = batch.entries.filter(M.hasIgnored).length;
    const reviewed = batch.entries.some(M.hasProtection);
    const what = reviewed ? '复核可删除的' : batch.kind === 'stale' ? '删除陈旧可删的' : '删除可安全删除的';
    safeBtn.textContent = batch.kind === 'none' ? '不提供批量删除'
      : ignoredN ? `${what}（${batch.entries.length}，其中 ${ignoredN} 个含忽略文件）` : `${what}（${batch.entries.length}）`;
    safeBtn.disabled = state.loading || isExternalView || batch.kind === 'none' || batch.entries.length === 0 || state.project === 'all';
    safeBtn.title = isExternalView ? '外部工作树只能逐个显示或接管，Argo 不批量删除它们'
      : batch.kind === 'none' ? batch.reason
        : state.project === 'all' ? '全部项目视图只读；切到一个具体项目再批量删除'
          : state.q ? '批量删除不受搜索限制，按当前筛选覆盖整个项目' : '';
    pruneBtn.textContent = `清理失效记录（${counts.invalid}）`;
    pruneBtn.disabled = state.loading || isExternalView || counts.invalid === 0 || state.project === 'all';
    pruneBtn.title = isExternalView ? '外部工作树不参与失效清理'
      : state.project === 'all' ? '全部项目视图只读；切到一个具体项目再清理' : '';
    if (state.filter === 'rescued') { paintRescued(); return; }
    if (isExternalView) { paintExternal(); return; }
    const rows = M.searchEntries(M.filterEntries(all, state.filter), state.q);
    if (state.q && !state.loading) summary.textContent = `匹配 ${rows.length} 个 · ` + summary.textContent;
    if (state.loading && !all.length) {
      listEl.replaceChildren(h('div.wt-empty', '正在读取工作树…'));
      return;
    }
    if (!rows.length) {
      listEl.replaceChildren(h('div.wt-empty', !all.length ? '这个项目还没有 Git 工作树' : state.q ? '没有匹配的工作树' : '这个筛选下没有工作树'));
      return;
    }
    // Grouped by repository; a group header folds its rows. One repository
    // needs no header.
    const groups = M.groupEntries(rows);
    const useMorph = typeof mainTbody.insertBefore === 'function' && 'attributes' in mainTbody;
    let existingRows = null;
    if (useMorph) {
      existingRows = new Map();
      for (const child of mainTbody.childNodes) {
        if (child._key !== undefined) existingRows.set(child._key, child);
      }
    }
    const timeBucket = Math.floor(Date.now() / 60000);
    const body = [];
    for (const g of groups) {
      const folded = state.collapsed.has(g.repo);
      if (groups.length > 1) {
        const safeN = g.entries.filter((e) => e.safe).length;
        body.push(h('tr.wt-group', { key: 'group:' + g.repo, dataset: { repo: g.repo } }, h('td', { colspan: 10 },
          h('button.wt-group-toggle', {
            type: 'button', 'aria-expanded': String(!folded), title: g.repo,
            onclick: () => { if (folded) state.collapsed.delete(g.repo); else state.collapsed.add(g.repo); paint(); },
          }, icon(folded ? 'chevron' : 'chevronDown'), h('span.wt-group-name', g.name),
          h('span.wt-group-count', `${g.entries.length} 个${safeN ? ` · 可安全删除 ${safeN}` : ''}`)))));
      }
      if (!folded) {
        for (const e of M.sortEntries(g.entries, state.sort)) body.push(row(e, existingRows, timeBucket));
      }
    }
    mainCaption.textContent = `工作树 · ${projectName(state.project)}`;
    if (listEl.childNodes[0] !== mainScroll || listEl.childNodes.length !== 1) listEl.replaceChildren(mainScroll);
    if (useMorph) morph(mainTbody, body);
    else mainTbody.replaceChildren(...body);
  }

  // External worktrees: scan roots the user added explicitly and the linked
  // checkouts found under them. Everything stays hidden until shown or adopted
  // one tree at a time; Argo never deletes an adopted one. This is a filter
  // view inside the same dialog, not another modal.
  function paintExternal() {
    const readOnly = state.project === 'all';
    const rows = EM.searchExternal(state.external, state.q);
    const rootChips = (state.scanRoots || []).map((root) => h('span.wt-scan-root', { title: root },
      h('code', root),
      readOnly ? null : h('button.icon-btn.wt-scan-remove', {
        type: 'button', 'aria-label': `移除扫描根 ${root}`, title: '移除扫描根（已显示/接管的工作树保留）',
        onclick: () => removeScanRoot(root),
      }, icon('x'))));
    const head = h('div.wt-ext-head',
      h('span.wt-ext-title', `扫描根（${(state.scanRoots || []).length}）`),
      h('span.fill'),
      readOnly ? h('span.hint', '全部项目视图只读') : h('button.btn.sm', { type: 'button', onclick: () => addScanRoot() }, icon('folderPlus'), '添加扫描根…'));
    const rootRow = rootChips.length
      ? h('div.wt-scan-roots', { role: 'list', 'aria-label': '扫描根' }, ...rootChips)
      : h('p.hint', readOnly ? '全部项目视图不读取扫描根。' : '还没有扫描根。添加一个目录后，只读取它里面的 Git 工作树（深度 8、最多 2 万个目录，不启动 git 进程）。');

    if (state.loading && !state.external.length) {
      listEl.replaceChildren(head, rootRow, h('div.wt-empty', '正在读取…'));
      return;
    }
    if (!rows.length) {
      listEl.replaceChildren(head, rootRow, h('div.wt-empty', state.q ? '没有匹配的外部工作树' : '扫描根里没有发现项目仓库之外的工作树'));
      return;
    }
    const tr = (e) => h('tr.wt-ext-row' + (e.missing ? '.invalid' : ''), { dataset: { path: e.path } },
      h('td.wt-path-cell', h('div.wt-path', { title: e.path },
        icon('worktree'),
        h('span.wt-repo', e.repoName || basename(e.repo || '')),
        h('span.wt-name', basename(e.path)),
        e.branch ? h('span.wt-branch', { title: '分支' }, icon('branch'), e.branch) : (e.detached ? h('span.wt-branch', '分离 HEAD') : null)),
        h('div.wt-reasons', [e.scanRoot ? '扫描根 ' + e.scanRoot : '', e.error].filter(Boolean).join(' · '))),
      h('td', h('span.wt-badge' + (EM.stateTone(e) ? '.' + EM.stateTone(e) : ''), EM.stateLabel(e))),
      h('td.wt-ext-actions', EM.extActions(e).map((a) => h('button.btn.sm' + (a.primary ? '.primary' : '') + (a.danger ? '.danger' : ''), {
        type: 'button', title: a.title || null, 'aria-label': `${a.label} ${e.path}`,
        disabled: readOnly,
        onclick: () => setExternal(e, a.id),
      }, a.label))));
    const table = h('table.wt-table',
      h('caption.sr-only', `外部工作树 · ${projectName(state.project)}`),
      h('thead', h('tr', h('th', { scope: 'col' }, '工作树'), h('th', { scope: 'col' }, '状态'), h('th', { scope: 'col' }, '操作'))),
      h('tbody', rows.map(tr)));
    listEl.replaceChildren(head, rootRow, h('div.wt-scroll', table));
  }

  async function addScanRoot() {
    const paths = await pickFolder({ title: '添加外部工作树扫描根', multi: true });
    if (!paths?.length || state.closed || !hostFocused(state.hostID)) return;
    for (const path of paths) {
      try {
        await dialogApi.addWorktreeScanRoot(state.project, path);
        toast(`已添加扫描根 ${path}`);
      } catch (e) { toastError('添加扫描根失败：', e); }
    }
    await Promise.all([load(), hostFocused(state.hostID) ? refreshProjectViews().catch(() => { /* the next frame re-reads */ }) : null]);
  }

  async function removeScanRoot(root) {
    try {
      await dialogApi.removeWorktreeScanRoot(state.project, root);
      toast(`已移除扫描根 ${root}（已显示/接管的工作树保留）`);
      await Promise.all([load(), hostFocused(state.hostID) ? refreshProjectViews().catch(() => {}) : null]);
    } catch (e) { toastError('移除扫描根失败：', e); }
  }

  async function setExternal(entry, next) {
    try {
      await dialogApi.setExternalWorktree(state.project, { path: entry.path, state: next });
      const word = next === EM.STATE_ADOPTED ? '已接管' : next === EM.STATE_SHOWN ? (entry.state === EM.STATE_ADOPTED ? '已解除接管' : '已显示') : '已隐藏';
      toast(`${word} ${basename(entry.path)}`);
      // Showing/adopting adds a view-only sidebar root; hiding removes it.
      // Re-read the workspace views directly rather than waiting on the
      // debounced worktree watch frame.
      await Promise.all([load(), hostFocused(state.hostID) ? refreshProjectViews().catch(() => {}) : null]);
    } catch (e) { toastError('更新外部工作树失败：', e); }
  }

  // FT139-01: commits the confirmed prune saved under refs/argo/rescue/. Each
  // row can become a worktree again, be reviewed, or be deleted; every
  // action names the commit the row shows, so a ref that moved is refused.
  function paintRescued() {
    const rows = M.rescuedRows(state.rescued, state.q);
    if (state.loading && !rows.length) { listEl.replaceChildren(h('div.wt-empty', '正在读取…')); return; }
    if (!rows.length) {
      listEl.replaceChildren(h('div.wt-empty', state.q ? '没有匹配的保存提交' : '没有保存的提交：清理失效记录时勾选「先把提交保存到 refs/argo/rescue/」才会有'));
      return;
    }
    const all = state.project === 'all';
    const note = all ? '全部项目视图只读；切到一个具体项目再操作' : '';
    const row = (r) => h('tr.wt-rescued', { dataset: { ref: r.ref, repo: r.repo } },
      h('td.wt-path-cell', h('div.wt-path', { title: r.ref }, icon('branch'), h('span.wt-repo', r.repoName || basename(r.repo)), h('span.wt-name', r.name)),
        h('div.wt-reasons', M.rescueText(r))),
      h('td.wt-actions',
        h('button.btn.sm', { type: 'button', disabled: all, title: note || null, onclick: () => checkoutRescued(r) }, '新建 worktree…'),
        h('button.btn.sm', { type: 'button', onclick: () => reviewRescued(r) }, '审阅提交'),
        h('button.btn.sm.danger', { type: 'button', disabled: all, title: note || null, onclick: () => deleteRescued(r) }, '删除…')));
    const th = (t) => h('th', { scope: 'col' }, t);
    listEl.replaceChildren(h('div.wt-scroll', h('table.wt-table',
      h('caption.sr-only', `已保存的提交 · ${projectName(state.project)}`),
      h('thead', h('tr', th('保存的提交'), th('操作'))), h('tbody', rows.map(row)))));
  }

  async function checkoutRescued(r) {
    const branch = h('input.text.code', { id: 'wt-rescue-branch', spellcheck: 'false', autocomplete: 'off', value: r.worktree || '' });
    const err = h('div.error-text', { role: 'alert' });
    const res = await modal({
      title: '从保存的提交新建 worktree', center: true,
      body: h('div.wt-confirm', h('p', h('code', r.ref)), h('p.hint', M.rescueText(r)),
        h('div.form-row', h('label', { for: 'wt-rescue-branch' }, '新分支'), branch),
        h('p.hint', '新分支指向这个提交；保存的引用保留，确认没用了再删除。'), err),
      init: () => setTimeout(() => branch.focus(), 0),
      buttons: [{ label: '取消', value: null }, { label: '新建', primary: true, onClick: async () => {
        try { return await dialogApi.checkoutRescued(state.project, { repo: r.repo, ref: r.ref, commit: r.commit, branch: branch.value.trim() }); }
        catch (e) { err.textContent = e.message; return false; }
      } }],
    });
    if (res?.path) reloadAfter(`已新建 worktree ${res.path}`);
  }

  async function reviewRescued(r) {
    if (state.closed || !hostFocused(state.hostID)) return;
    const originWsId = app.wsId;
    if (!app.ws?.roots?.some((x) => x.path === r.repo)) { toast('当前工作区没有这个仓库，切到含有它的工作区再审阅', 'warn'); return; }
    try {
      const found = await dialogApi.gitObjects({ ws: originWsId, dir: r.repo, tokens: [r.commit] });
      if (state.closed || !hostFocused(state.hostID) || app.wsId !== originWsId) return;
      const commit = (found?.commits || [])[0];
      if (!commit) { toast('仓库里找不到这个提交', 'warn'); return; }
      state.ctl?.close(null);
      bus.emit('commit-review', { hostID: state.hostID, ws: originWsId, ctx: rootKey(r.repo), dir: r.repo, commit });
    } catch (e) { if (!state.closed && hostFocused(state.hostID)) toastError('打开审阅失败：', e); }
  }

  async function deleteRescued(r) {
    const ok = await confirmDialog('删除保存的提交？',
      `${r.repoName || basename(r.repo)} · ${r.name}：${M.rescueText(r)}。删除后这个提交不再有引用，git 回收后无法找回。`,
      { ok: '删除', danger: true });
    if (!ok) return;
    try {
      await dialogApi.deleteRescued(state.project, { repo: r.repo, ref: r.ref, commit: r.commit });
      reloadAfter(`已删除保存的提交 ${r.name}`);
    } catch (e) { toastError('删除失败：', e); load(); }
  }

  // A response may land while the user is operating on the table. Its data is
  // already in state; hold the DOM swap until the same dialog, host and
  // project are still current and the user is not mid-gesture. Manual rounds
  // paint at once unless the user interacted after the request started;
  // background rounds wait for the quiet window. A deferred paint only
  // re-checks these local conditions; it never issues another request.
  function paintAllowed({ manual, startedAt, project, host }) {
    if (state.closed || project !== state.project || host !== state.hostID || activeHostID() !== state.hostID) return false;
    if (state.pointerDown) return false;
    if (document.querySelectorAll('.dialog').length > 1) return false;
    // The interaction that started a manual round does not defer it. A later
    // interaction does, but only until the user has been quiet for the same
    // window; a deferred manual answer must still appear.
    if (manual && state.lastInteraction <= startedAt) return true;
    return Date.now() - state.lastInteraction >= QUIET_MS;
  }

  function clearPendingPaint() {
    if (state.paintTimer) { clearTimeout(state.paintTimer); state.paintTimer = 0; }
    state.pendingPaint = null;
  }

  function paintDelay() {
    if (activeHostID() === state.hostID && !state.pointerDown && document.querySelectorAll('.dialog').length <= 1) {
      return Math.max(50, QUIET_MS - (Date.now() - state.lastInteraction));
    }
    return 200;
  }

  function commitPaint(round) {
    if (state.closed || round.project !== state.project || round.host !== state.hostID) return;
    state.pendingPaint = round;
    if (paintAllowed(round)) { clearPendingPaint(); paint(); return; }
    if (state.paintTimer) return;
    const tick = () => {
      state.paintTimer = 0;
      const cur = state.pendingPaint;
      if (state.closed || !cur || cur.project !== state.project || cur.host !== state.hostID) { state.pendingPaint = null; return; }
      if (paintAllowed(cur)) { state.pendingPaint = null; paint(); return; }
      state.paintTimer = setTimeout(tick, paintDelay());
    };
    state.paintTimer = setTimeout(tick, paintDelay());
  }

  // silent reloads come from the watch subscription: they must not flip the
  // loading flag (that disables the action buttons) or clear an error the
  // user is reading. Every round, silent or not, is gated by the same
  // generation so an older answer (from a project switch or an earlier
  // refresh) is always dropped; in-flight requests are left to finish rather
  // than aborted, except when the dialog closes.
  async function load({ silent = false } = {}) {
    if (state.closed || !hostFocused(state.hostID)) return;
    // A background round waits for the manual round (list and precheck) to
    // finish. Starting it now would bump seq and discard the user's answer.
    if (silent && state.manualInFlight) {
      scheduleBackground();
      return;
    }
    const ctl = new AbortController();
    state.controllers.add(ctl);
    const seq = ++state.seq;
    const manual = !silent;
    const roundProject = state.project;
    const roundHost = state.hostID;
    const startedAt = Date.now();
    if (manual) {
      state.manualSeq = seq;
      state.manualInFlight = true;
      state.loading = true;
      state.error = '';
      paint();
    }
    try {
      const res = await dialogApi.worktrees(state.project, { signal: ctl.signal });
      if (seq !== state.seq || state.closed || !hostFocused(state.hostID)) return;
      const protect = localProtection(state.hostID);
      state.list = (Array.isArray(res?.worktrees) ? res.worktrees : []).map((e) => enrichEntry(e, protect));
      state.warnings = Array.isArray(res?.warnings) ? res.warnings : [];
      state.repos = Array.isArray(res?.repos) ? res.repos : [];
      state.rescued = Array.isArray(res?.rescued) ? res.rescued : [];
      state.external = Array.isArray(res?.external) ? res.external : [];
      state.scanRoots = Array.isArray(res?.scanRoots) ? res.scanRoots : [];
    } catch (e) {
      if (state.closed || ctl.signal.aborted) return;
      if (silent || seq !== state.seq) return; // a background/superseded failure leaves the current view untouched
      state.error = '读取失败：' + errorLine(e);
      state.list = [];
      state.rescued = [];
      state.warnings = [];
      state.repos = [];
      state.external = [];
      state.scanRoots = [];
    } finally {
      state.controllers.delete(ctl);
      if (seq === state.seq && !state.closed) {
        // The newest round owns the loading flag, including a silent one that
        // started while a manual round was showing the 「正在读取…」 summary.
        state.loading = false;
        commitPaint({ manual, startedAt, project: roundProject, host: roundHost });
      }
      // A manual list round that was closed or superseded without starting
      // its precheck must release the ownership; a newer manual keeps it.
      if (manual && state.closed) state.manualInFlight = false;
      if (manual && seq === state.manualSeq && seq !== state.seq) state.manualInFlight = false;
    }
    if (seq === state.seq && !state.closed && hostFocused(state.hostID)) loadPrecheck(seq, manual, startedAt, roundProject, roundHost);
    else if (manual && seq === state.manualSeq) state.manualInFlight = false;
  }

  // featscan4 #5: read-only merge prediction + same-file warnings. It runs
  // after the listing so a slow merge-tree never blocks the table; the watch
  // hub's worktrees frames re-enter load() and therefore refresh this too.
  // Only the newest round may commit its result, and a closed dialog drops
  // every late response, a late error included. The precheck owns its own
  // abort controller so closing the dialog cancels an in-flight one too.
  async function loadPrecheck(seq, manual, startedAt, roundProject, roundHost) {
    if (state.closed || !hostFocused(state.hostID)) {
      if (manual && seq === state.manualSeq) state.manualInFlight = false;
      return;
    }
    const ctl = new AbortController();
    state.controllers.add(ctl);
    try {
      const precheck = await dialogApi.worktreePrecheck(state.project, state.precheckBase, { signal: ctl.signal });
      if (seq !== state.seq || state.closed || !hostFocused(state.hostID)) return;
      setPrecheck(precheck, '');
    } catch (e) {
      if (state.closed || !hostFocused(state.hostID) || ctl.signal.aborted || seq !== state.seq) return;
      setPrecheck(null, errorLine(e));
    } finally {
      state.controllers.delete(ctl);
      // The manual round owns the visible answer until its precheck settles;
      // a background round cannot start before this point.
      if (manual && seq === state.manualSeq) state.manualInFlight = false;
    }
    if (seq === state.seq && !state.closed && hostFocused(state.hostID)) commitPaint({ manual, startedAt, project: roundProject, host: roundHost });
  }

  function reloadAfter(message) {
    toast(message);
    load();
  }

  function keepGroups(plan) {
    return h('div.wt-keep-groups', plan.groups.map((g) => h('details.wt-keep-group', { open: true, dataset: { kind: g.kind } },
      h('summary', g.label),
      g.reasons.length ? h('ul.wt-files', g.reasons.map((r) => h('li', r))) : null,
      g.items.length ? h('ul.wt-files.wt-keep-items', g.items.map((it) => h('li', it.label))) : null)));
  }

  // One top-anchored review surface for a single delete and for a protected
  // batch. Protected rows start unchecked; every checked row is deleted with
  // its own expectedHead + fingerprint, so a moved branch is kept and named.
  async function openReview(entries, { changed = false, staleOnly = false } = {}) {
    if (state.closed || !hostFocused(state.hostID)) return false;
    if (entries.some((e) => e._protectionStamp === undefined)) {
      const protect = localProtection(state.hostID);
      entries = entries.map((e) => e._protectionStamp === undefined ? enrichEntry(e, protect) : e);
    }
    if (entries.length === 1 && removalPlanOf(entries[0]).blocked) { toast(removalPlanOf(entries[0]).blocked, 'warn'); return false; }
    const selected = new Set(entries.filter((e) => entries.length === 1 || !M.hasProtection(e)).map((e) => e.path));
    const err = h('div.error-text', { role: 'alert' });
    let okEl = null;
    const update = () => {
      if (!okEl) return;
      const force = entries.some((e) => selected.has(e.path) && removalPlanOf(e).force);
      okEl.textContent = `${force ? '强制删除' : '删除'}${entries.length === 1 ? '' : ` ${selected.size} 个`}`;
      okEl.disabled = selected.size === 0;
    };
    const rows = entries.map((entry) => {
      const plan = removalPlanOf(entry);
      const box = h('input', {
        type: 'checkbox', checked: selected.has(entry.path) ? true : undefined,
        'aria-label': `删除 ${entry.path}`,
        onchange: () => { if (box.checked) selected.add(entry.path); else selected.delete(entry.path); update(); },
      });
      return h('section.wt-confirm.wt-review-row', { dataset: { path: entry.path } },
        h('label.wt-review-choice', box, h('span.wt-review-path', h('code', entry.path)),
          plan.protected ? h('span.wt-badge.warn', '有保留原因') : null),
        changed ? h('p.bad.wt-changed', '确认之后这个工作树的文件、提交、进程占用或保留状态发生了变化，什么都没删。下面是现在的状态，请重新复核。') : null,
        keepGroups(plan),
        plan.occupantsUnknown ? h('p.hint.wt-occupants-unknown', '这次没能读取工作树里的进程，无法判断是否有人正在使用。') : null,
        plan.files.length ? h('ul.wt-files', plan.files.map((f) => h('li', h('code', f))), plan.filesMore ? h('li', '…') : null) : null,
        plan.ignored ? h('p.bad', plan.ignoredText + '。') : null,
        entry.sparse?.length ? h('p.hint.wt-sparse-note', `部分检出：${dirsText(entry.sparse)}。目录集外的文件不在磁盘上，也不算改动。`) : null,
        plan.unmergedCommits ? h('p.bad', `有 ${plan.unmergedCommits} 个未合入 ${entry.base || 'base'} 的提交，删除后仍可从分支找回。`) : null,
        entry.archiveCommand ? h('p.wt-archive-note', '删除前会先运行归档命令：', h('code', entry.archiveCommand)) : null,
        h('p.hint.wt-expected-head', `复核 HEAD ${String(entry.head || '').slice(0, 12) || '未知'}；执行时若已变化，这个工作树不会删除。`),
        h('p.hint', M.branchRemovalText(entry, deleteBranch.checked)));
    });
    const ok = await modal({
      title: entries.length === 1 ? '复核删除工作树' : `批量复核 ${entries.length} 个工作树`,
      center: false,
      body: h('div.wt-review',
        h('p.hint', entries.length === 1 ? '按保留原因复核；取消勾选或关闭都会保留。' : '有非 Git 保留原因的项默认不删。逐项勾选后才会删除；未勾选的保留。'),
        ...rows, err),
      buttons: [{ label: entries.length === 1 ? '取消' : '保留未勾选的', value: null }, {
        label: '删除', danger: true, onClick: async (ctl) => {
          err.textContent = '';
          const chosen = entries.filter((e) => selected.has(e.path));
          if (!chosen.length) { err.textContent = '没有勾选要删除的工作树'; return false; }
          const outcome = await runReviewed(chosen, { staleOnly });
          if (outcome.fresh) {
            const away = ctl.background || state.closed || !hostFocused(state.hostID);
            ctl.close(null);
            const fresh = outcome.fresh;
            if (away) {
              toast(`没有删除 ${basename(fresh.path)}：HEAD 或工作状态有变化，需要重新复核`, 'warn', !state.closed && hostFocused(state.hostID) ? { action: { label: '重新确认', run: () => { if (!state.closed && hostFocused(state.hostID)) openReview([fresh], { changed: true, staleOnly }); } } } : undefined);
            } else {
              setTimeout(() => { if (!state.closed && hostFocused(state.hostID)) openReview([fresh], { changed: true, staleOnly }); }, 0);
            }
          }
          return true;
        },
      }],
      init: (ctl) => { ctl.box.classList.add('wt-review-dialog'); okEl = ctl.box.querySelector('footer .danger'); update(); },
      onLate: () => {}, // runReviewed reports the real per-row outcome itself.
    });
    return ok;
  }

  async function runReviewed(entries, { staleOnly = false } = {}) {
    const failed = [], removed = [];
    let fresh = null;
    const paths = entries.map((e) => e.path);
    await whileRemovingRoots(paths, async () => {
      for (const entry of entries) {
        if (!hostFocused(state.hostID)) {
          failed.push({ path: entry.path, error: '已切换到其他主机，无法核验保留状态，未继续删除' });
          continue;
        }
        // Each preceding deletion awaited the server. A later row can
        // have acquired a new draft while this dialog was in the background.
        if (localChanged(entry, localProtection(state.hostID))) {
          failed.push({ path: entry.path, error: '文件草稿、MR 或最近上下文已变化，未删除，请重新复核' });
          continue;
        }
        const pid = M.projectFor(entry, state.project);
        if (!pid) { failed.push({ path: entry.path, error: '无法确定所属项目' }); continue; }
        try {
          const res = await dialogApi.removeWorktree(pid, {
            path: entry.path, force: true, fingerprint: entry.fingerprint, expectedHead: entry.head,
            deleteBranch: deleteBranch.checked, confirmIgnored: M.hasIgnored(entry), requireStale: staleOnly,
            // The review dialog listed the outside processes/unknown state;
            // this is the explicit confirmation, not the Git/ignored --force.
            ignoreOccupants: true,
          });
          removed.push(res);
        } catch (e) {
          if (e?.status === 409 && e.body?.entry && !fresh) {
            fresh = hostFocused(state.hostID) ? enrichEntry(e.body.entry, localProtection(state.hostID)) : e.body.entry;
          }
          const detail = archiveDetail(e);
          failed.push({ path: entry.path, error: errorLine(e), ...(detail ? { archive: detail } : {}) });
        }
      }
    }, state.hostID);
    toast(`已删除 ${removed.length} 个${failed.length ? `，${failed.length} 个保留/失败` : ''}`, failed.length ? 'warn' : '');
    const archived = failed.filter((f) => f.archive);
    if (archived.length && !state.closed && hostFocused(state.hostID)) showArchiveFailures(archived);
    else if (failed.length) toast(failed.map((f) => `${basename(f.path)}：${f.error}`).join('\n'), 'warn');
    if (!state.closed && hostFocused(state.hostID)) await load();
    return { removed, failed, fresh };
  }

  async function forceDialog(entry, { changed = false } = {}) {
    return openReview([entry], { changed });
  }

  // A safe entry with files matched by .gitignore is still deletable, but only
  // after a confirmation that says those files cannot be recovered. The server
  // refuses without confirmIgnored, so the dialog is not just advisory.
  async function confirmDelete(entry) {
    const plan = M.removalPlan(entry);
    if (!entry.archiveCommand && !plan.ignored) return true;
    const body = h('div.wt-confirm',
      h('p', h('code', entry.path)),
      entry.archiveCommand ? h('p.wt-archive-note', '删除前会先运行归档命令：', h('code', entry.archiveCommand)) : null,
      plan.ignored ? h('p.bad', plan.ignoredText + '。') : null);
    const ok = await modal({
      title: '删除工作树？', center: true, body,
      buttons: [{ label: '取消', value: false }, { label: '删除', value: true, danger: true }],
    });
    return ok === true;
  }

  async function removeOne(entry, force) {
    const pid = M.projectFor(entry, state.project);
    if (!pid) { toast('无法确定这个工作树属于哪个项目', 'err'); return; }
    if (!hostFocused(state.hostID) || localChanged(entry, localProtection(state.hostID))) {
      toast('文件草稿、MR 或最近上下文已变化，未删除，请重新复核', 'warn');
      if (!state.closed && hostFocused(state.hostID)) await load();
      return;
    }
    if (!force) {
      if (!await confirmDelete(entry)) return;
      // A safe entry can still become unsafe between list and delete; the
      // server answers 409 with the fresh entry, so fall through to the
      // confirmation instead of forcing silently.
      try {
        await whileRemovingRoots([entry.path], () => dialogApi.removeWorktree(pid, {
          path: entry.path, fingerprint: entry.fingerprint, deleteBranch: deleteBranch.checked,
          confirmIgnored: M.hasIgnored(entry),
        }), state.hostID);
        reloadAfter(`已删除 ${basename(entry.path)}`);
      } catch (e) {
        const detail = archiveDetail(e);
        if (detail && !state.closed && hostFocused(state.hostID)) showArchiveFailures([{ path: entry.path, archive: detail }]);
        else if (e?.status === 409 && e.body?.entry && !state.closed && hostFocused(state.hostID)) forceDialog(e.body.entry, { changed: !!e.body.changed });
        else toastError('删除失败：', e);
      }
      return;
    }
    forceDialog(entry);
  }

  // Only the entries the user just confirmed are sent; the server removes
  // nothing outside that list (WS-1).
  async function runSafe(entries, includeIgnored, staleOnly, projectID = state.project) {
    if (!hostFocused(state.hostID)) {
      toast('已切换到其他主机，批量删除已取消', 'warn');
      return;
    }
    const currentLocal = localProtection(state.hostID);
    if (entries.some((e) => localChanged(e, currentLocal))) {
      toast('有工作树的文件草稿、MR 或最近上下文已变化，整批未删除，请重新复核', 'warn');
      await load();
      return;
    }
    try {
      const res = await whileRemovingRoots(entries.map((e) => e.path), () => dialogApi.removeSafeWorktrees(projectID, M.batchRequest(entries, { deleteBranch: deleteBranch.checked, includeIgnored, staleOnly })), state.hostID);
      const removed = res.removed?.length || 0;
      const failed = res.failed?.length || 0;
      toast(`已删除 ${removed} 个${failed ? `，${failed} 个失败` : ''}`);
      const archivedFailures = (res.failed || []).filter((f) => f.archive?.kind === 'archive');
      if (archivedFailures.length && !state.closed && hostFocused(state.hostID)) showArchiveFailures(archivedFailures);
      else if (failed) toast(res.failed.map((f) => `${basename(f.path)}：${f.error}`).join('\n'), 'warn');
    } catch (e) {
      toastError('批量删除失败：', e);
    }
    if (!state.closed && hostFocused(state.hostID)) load();
  }

  // The safe batch runs in two steps: worktrees without ignored files keep the
  // old flow, and the ones whose .gitignore-matched files would disappear are
  // listed and confirmed separately.
  // The 「陈旧可删」 preset runs the same two steps with staleOnly: the server
  // picks only stale entries and re-checks each one before removing it.
  async function safeRemove() {
    const originProject = state.project;
    const batch = M.batchPlan(state.list || [], state.filter);
    if (batch.kind === 'none') return;
    const staleOnly = batch.kind === 'stale';
    if (batch.entries.some(M.hasProtection)) {
      await openReview(batch.entries, { staleOnly });
      return;
    }
    const plain = batch.entries.filter((e) => !M.hasIgnored(e));
    const withIgnored = batch.entries.filter((e) => M.hasIgnored(e));
    if (!plain.length && !withIgnored.length) return;
    if (plain.length) {
      const archived = plain.filter((e) => e.archiveCommand).length;
      const ok = await confirmDialog(staleOnly ? '批量删除陈旧的工作树？' : '批量删除可安全删除的工作树？',
        `将删除 ${plain.length} 个工作树：没有运行中的 Agent/终端、没有其他进程占用、没有改动、已合入 base、未锁定${staleOnly ? '，且最后提交和目录修改都在 14 天前' : ''}。${deleteBranch.checked ? '已合入的分支会一并删除' : '分支会保留'}。${archived ? `其中 ${archived} 个删除前会先运行归档命令。` : ''}${withIgnored.length ? `另有 ${withIgnored.length} 个含有被忽略文件的工作树，会在下一步单独确认。` : ''}`,
        { ok: `删除 ${plain.length} 个`, danger: true });
      if (!ok || state.closed || !hostFocused(state.hostID) || state.project !== originProject) return;
      await runSafe(plain, false, staleOnly, originProject);
    }
    if (!withIgnored.length || state.closed || !hostFocused(state.hostID) || state.project !== originProject) return;
    const rows = h('ul.wt-files', withIgnored.map((e) => h('li',
      h('code', e.path), h('div.wt-reasons.wt-ignored', M.ignoredText(e)))));
    const second = await modal({
      title: '这些工作树含有被忽略的文件', center: true,
      body: h('div.wt-confirm',
        h('p', `${withIgnored.length} 个可安全删除的工作树含有被 .gitignore 忽略的文件。删除后这些文件无法恢复。`),
        rows),
      buttons: [{ label: '保留它们', value: false }, { label: `仍然删除 ${withIgnored.length} 个`, value: true, danger: true }],
    });
    if (second !== true || state.closed || !hostFocused(state.hostID) || state.project !== originProject) return;
    await runSafe(withIgnored, true, staleOnly, originProject);
  }

  // BG80-01: list the records first, clear only the confirmed ones. A record
  // whose HEAD commit nothing else holds stays unless its 「先保存提交」 is
  // ticked (the server then creates refs/argo/rescue/… before clearing).
  async function prune() {
    const originProject = state.project;
    if (originProject === 'all') return;
    const plan = M.prunePlan(state.list);
    if (!plan.length) return;
    const rescue = new Set();
    let okEl = null;
    const count = () => M.pruneRequest(plan, rescue).paths.length;
    const update = () => { if (!okEl) return; okEl.textContent = `清理 ${count()} 个`; okEl.disabled = count() === 0; };
    const rows = h('ul.wt-files.wt-prune-list', plan.map((r) => h('li', { dataset: { path: r.path } },
      h('code', r.path), h('span.hint', ' · ' + r.what),
      r.unreferenced ? h('div.wt-reasons.wt-ignored', 'HEAD 上的提交没有任何分支或标签引用，清理后会丢失；默认不清理。',
        h('label.wt-check', h('input', {
          type: 'checkbox', 'aria-label': `先保存 ${r.path} 的提交再清理`,
          onchange: (e) => { if (e.target.checked) rescue.add(r.path); else rescue.delete(r.path); update(); },
        }), '先把提交保存到 refs/argo/rescue/ 再清理')) : null)));
    const ok = await modal({
      title: '清理失效记录？', center: true,
      body: h('div.wt-confirm',
        h('p', `这些工作树的目录已不存在。清理只删除 Git 里它们各自的登记（含 HEAD 和 reflog），不碰其它工作树。`),
        rows),
      buttons: [{ label: '取消', value: false }, { label: `清理 ${count()} 个`, value: true, danger: true }],
      init: (ctl) => { okEl = ctl.box.querySelector('footer .danger'); update(); },
    });
    if (ok !== true || state.closed || !hostFocused(state.hostID) || state.project !== originProject) return;
    const body = M.pruneRequest(plan, rescue);
    if (!body.paths.length) return;
    try {
      const res = await whileRemovingRoots(body.paths, () => dialogApi.pruneWorktrees(originProject, body), state.hostID);
      const failed = res.failed || [];
      const saved = (res.rescued || []).map((r) => `${basename(r.path)} → ${r.ref}`);
      reloadAfter(`已清理 ${res.removedCount || 0} 个失效记录${saved.length ? `，已保存提交：${saved.join('、')}` : ''}`);
      if (failed.length) toast(failed.map((f) => `${basename(f.path)}：${f.error}`).join('\n'), 'warn');
    } catch (e) {
      toastError('清理失败：', e);
    }
  }

  project.addEventListener('change', () => {
    const next = project.value;
    if (next !== state.project) {
      state.project = next;
      // A committed precheck belongs to the old Project: its summary/error
      // must not sit under the new Project's list while the new precheck is
      // still in flight. Same-project refreshes keep the old value to avoid a
      // needless blank.
      setPrecheck(null, '');
      mainScroll.scrollTop = 0;
      mainScroll.scrollLeft = 0;
    }
    load();
  });

  bodyEl.append(
    h('div.wt-toolbar',
      h('div.wt-toolbar-row',
        h('label.wt-project-label', { for: 'wt-project' }, '项目'), project, search, sort,
        h('span.fill'), refreshBtn),
      filters,
      h('div.wt-toolbar-row', safeBtn, pruneBtn, h('span.fill'), precheckSummaryEl, precheckWarningEl, summary)),
    deleteBranchRow, errBox, listEl);
  paint();

  // Event-driven refresh while the dialog is open. The watch hub coalesces
  // git/file activity into worktrees frames; this merges a burst into one
  // reload and defers it until the user has been idle for a quiet window.
  // A manual round owns the answer until its list and precheck settle, so a
  // background round never bumps seq under it. Manual refresh and project
  // switches still start immediately. The bus and DOM listeners are torn down
  // on dismiss, so a switched project/host leaves nothing behind.
  let quietTimer = 0;
  const domAbort = new AbortController();
  state.lastInteraction = 0;
  const markInteraction = () => { state.lastInteraction = Date.now(); };
  const clearPointer = () => { state.pointerDown = false; };
  const scheduleBackground = () => {
    clearTimeout(quietTimer);
    const tick = () => {
      if (state.closed || activeHostID() !== state.hostID) return;
      // A nested confirmation (prune, rescue, forced delete) owns the table's
      // actions; hold the background reload until it closes so the repaint
      // cannot race the operation. Also respect the post-interaction quiet
      // window and the manual round's ownership.
      const nestedOpen = document.querySelectorAll('.dialog').length > 1;
      const elapsed = Date.now() - state.lastInteraction;
      if (state.manualInFlight || nestedOpen || elapsed < QUIET_MS) {
        const delay = !state.manualInFlight && !nestedOpen ? Math.max(50, QUIET_MS - elapsed) : 200;
        quietTimer = setTimeout(tick, delay);
        return;
      }
      load({ silent: true });
    };
    quietTimer = setTimeout(tick, 400);
  };
  const offWatch = bus.on('worktrees-changed', scheduleBackground);
  const dialog = modal({
    title: '管理工作树', center: true, body: bodyEl,
    buttons: [{ label: '关闭', value: null }],
    init: (ctl) => {
      ctl.box.classList.add('wt-dialog');
      state.ctl = ctl;
      // Cover the whole dialog (table rows and footer buttons). `click` is
      // included because a synthetic element.click() (and some automation)
      // dispatches click without pointerdown; change/input cover the project
      // selector and the search/sort fields.
      for (const type of ['pointerdown', 'click', 'keydown', 'change', 'input']) {
        ctl.box.addEventListener(type, markInteraction, { capture: true, signal: domAbort.signal });
      }
      ctl.box.addEventListener('pointerdown', () => { state.pointerDown = true; }, { capture: true, signal: domAbort.signal });
      ctl.box.addEventListener('pointerup', clearPointer, { capture: true, signal: domAbort.signal });
      ctl.box.addEventListener('pointercancel', clearPointer, { capture: true, signal: domAbort.signal });
      // The release can land outside the dialog; never leave a stale held
      // state behind.
      window.addEventListener('pointerup', clearPointer, { capture: true, signal: domAbort.signal });
      window.addEventListener('pointercancel', clearPointer, { capture: true, signal: domAbort.signal });
      window.addEventListener('blur', clearPointer, { capture: true, signal: domAbort.signal });
    },
  });
  dialog.then(() => {
    state.closed = true;
    state.manualInFlight = false;
    state.pointerDown = false;
    offWatch();
    clearTimeout(quietTimer);
    clearPendingPaint();
    domAbort.abort();
    for (const ctl of state.controllers) ctl.abort();
    state.controllers.clear();
  });
  await load();
  return true;
}

register('manageWorktrees', {
  title: '管理工作树…', run: () => openWorktrees(), icon: 'worktree', category: '项目',
  enabled: () => !!app.projects?.length,
});

// The repository menu gets the same entry; the dialog opens on that Project.
extendSidebar({
  menu: (ws, it) => {
    if (!(it.kind === 'main' || it.kind === 'repo')) return [];
    return [{ label: '管理工作树…', icon: 'worktree', onClick: () => openWorktrees({ projectId: ws.projectId }) }];
  },
});
