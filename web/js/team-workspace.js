// The team uses the existing Agent feed for its outline. Full records only
// enrich the selected member; neither transcript nor artifacts gate the tree.
import { h, morph, store, cliLogo, memoChildren, icon } from './util.js';
import { toast } from './ui.js';
import { copyText } from './clipboard.js';
import { groupFamilies, teamTreeRows, teamModelGroups, teamRootKey, teamNodeKey, memberLifecycle, taskAsk, reportBadge, teamOutlineComponents, guardBadge, mutationLine } from './team-model.js';
import { normalTeamResult, teamReviewState as reviewStateOf, teamMemberState as stateOf, TEAM_BOARD_LANES, teamBoardLane, teamBoardProgress } from './team-board-model.js';
import { normalizeTeamLayout, buildTeamTimeline, formatTimelineSpan, formatCompactTokens, formatStepClock, firstTimelineMs } from './team-timeline-model.js';
import { workerCounts } from './lead-badge-model.js';
import { activeHostID, workspaceKey } from './host-client.js';
import { app } from './state.js';

export { normalTeamResult } from './team-board-model.js';
export const teamMembers = (p) => p.agent?.members || p.detail?.members || [];
// Personal browsing only. This key is deliberately outside page-state's Mac
// mirror; records contain no task names, report text or acknowledgement state.
const RESULT_OPENED_KEY = 'loom.teamResultOpened';
const validEnded = (ended) => typeof ended === 'string' && Number.isFinite(Date.parse(ended)) && Date.parse(ended) > 0;
export function teamResultKey(hostID, wsID, run, m) {
  return normalTeamResult(m) && validEnded(m.ended) ? [hostID, wsID, run, m.task.id, m.ended] : null;
}
let openedCache = null; // { raw: string | null, records: Array, set: Set<string> }
function readOpenedRaw() {
  try { return typeof localStorage !== 'undefined' ? localStorage.getItem(RESULT_OPENED_KEY) : undefined; }
  catch { return undefined; }
}
function openedResultsEntry() {
  if (store.unreadable(RESULT_OPENED_KEY)) { openedCache = null; return null; }
  const raw = readOpenedRaw();
  if (openedCache && raw !== undefined && openedCache.raw === raw) return openedCache;
  const records = store.get(RESULT_OPENED_KEY, []);
  if (store.unreadable(RESULT_OPENED_KEY)) { openedCache = null; return null; }
  if (!Array.isArray(records) || !records.every((r) => Array.isArray(r) && r.length === 5
    && r.slice(0, 4).every((v) => typeof v === 'string' && v) && validEnded(r[4]))) {
    store.reject(RESULT_OPENED_KEY);
    openedCache = null;
    return null;
  }
  const entry = { raw: raw === undefined ? null : raw, records, set: new Set(records.map((key) => JSON.stringify(key))) };
  openedCache = raw === undefined ? null : entry;
  return entry;
}
export function recordTeamResultOpened(key) {
  const entry = openedResultsEntry();
  if (!entry) return false;
  const { records, set } = entry;
  if (key && set.has(JSON.stringify(key))) return true;
  // A new ended version replaces only this exact scoped execution's record.
  const next = [...records.filter((r) => !r.slice(0, 4).every((v, i) => v === key[i])), key];
  const ok = store.set(RESULT_OPENED_KEY, next);
  if (ok) {
    const raw = readOpenedRaw();
    openedCache = raw === undefined ? null : { raw, records: next, set: new Set(next.map((k) => JSON.stringify(k))) };
  } else {
    openedCache = null;
  }
  return ok;
}
const treeRowsCache = new WeakMap(); // frozen members array -> Map(`${run}\0${leadId}` -> rows)
function cachedTeamTreeRows(members, run, leadId) {
  if (!Array.isArray(members) || !Object.isFrozen(members) || (members.length > 0 && !Object.isFrozen(members[0]))) {
    return teamTreeRows(members, run, { leadId });
  }
  let byKey = treeRowsCache.get(members);
  if (!byKey) { byKey = new Map(); treeRowsCache.set(members, byKey); }
  const key = `${run}\0${leadId ?? ''}`;
  let rows = byKey.get(key);
  if (!rows) { rows = teamTreeRows(members, run, { leadId }); byKey.set(key, rows); }
  return rows;
}
let memberContentKeySeq = 0;
const latestMembers = (members, run) => groupFamilies([{ id: '' }, ...members], run).slice(1);
export function firstTeamMember(members, run) {
  const latest = latestMembers(members, run);
  return latest.find((m) => memberLifecycle(m) === 'waiting') || latest.find((m) => memberLifecycle(m) === 'running')
    || latest.find((m) => memberLifecycle(m)) || null;
}
const nameOf = (m) => m.name || '未命名任务';
const ownerOf = (m) => m.task?.cli || m.cli || 'Agent';
export function memberModel(...records) {
  // Observed usage models precede explicit/requested models. Each group
  // retains the caller's source freshness order; CLI/profile is never a model.
  const values = [...records.map((r) => r?.usage?.model), ...records.flatMap((r) => [r?.model, r?.task?.model])];
  return values.find((v) => typeof v === 'string' && v.trim() && !/^(unknown|codex|claude|kimi|kimicc)$/i.test(v.trim()))?.trim() || '模型未知';
}
function memberAsk(m) {
  const text = m.task ? taskAsk(m.task) : m.ask?.text || m.ask?.question?.text;
  return typeof text === 'string' ? text : '';
}
// Search only the supplied current summary. A boolean ask and stale full
// detail cannot supply text, and an explicitly older round cannot become current.
export function teamMemberMatch(m, query, model = memberModel(m)) {
  const q = String(query || '').trim().toLocaleLowerCase();
  const named = `${nameOf(m)} ${m.familyName || ''} ${model} ${ownerOf(m)}`.toLocaleLowerCase().includes(q);
  const current = !m.task?.latest || m.task.latest === m.task.id;
  const ask = !!q && current && memberAsk(m).toLocaleLowerCase().includes(q);
  return named || ask ? { askMatch: ask ? '问题/阻塞正文命中' : '' } : null;
}
// Ordinary member search keeps latest-only family semantics. A complete
// execution ID instead reads raw task records; neither path performs I/O.
export function teamExecutionById(members, id) {
  if (id === null || id === undefined) return null;
  return (Array.isArray(members) ? members : []).find((m) => m.task && String(m.task.id) === String(id)) || null;
}

const EXECUTION_ID = /^t\d{4}-\d{6}-[0-9a-f]{8}$/;
export function teamExecutionQuery(members, query) {
  const input = String(query || '').trim(), prefixed = input.startsWith('task:'), id = prefixed ? input.slice(5) : input;
  return { id, exact: prefixed || EXECUTION_ID.test(id) || !!teamExecutionById(members, id) };
}

export function teamMemberRows(members, run, query) {
  const input = String(query || '').trim();
  if (!input) return [];
  const { id, exact: lookup } = teamExecutionQuery(members, query);
  if (lookup) {
    const exact = teamExecutionById(members, id);
    if (!exact) return [];
    const task = exact.task, round = Number.isFinite(task.round) && Number.isFinite(task.rounds)
      && task.round > 0 && task.rounds >= task.round ? `第 ${task.round}/${task.rounds} 轮` : '';
    return [{ member: exact, title: nameOf(exact), model: memberModel(exact), owner: ownerOf(exact), state: stateOf(exact), pos: [],
      exactExecution: true, executionID: String(task.id), round, historical: !!task.latest && String(task.latest) !== String(task.id) }];
  }
  const q = input.toLocaleLowerCase();
  return latestMembers(Array.isArray(members) ? members : [], run).flatMap((m) => {
    const title = nameOf(m), model = memberModel(m), owner = ownerOf(m);
    const match = teamMemberMatch(m, q, model);
    if (!match) return [];
    const at = title.toLocaleLowerCase().indexOf(q);
    return [{ member: m, title, model, owner, state: stateOf(m), ...match, pos: at < 0 ? [] : Array.from({ length: q.length }, (_, i) => at + i) }];
  });
}

export function teamMemberById(members, run, id) {
  if (id === null || id === undefined) return null;
  return latestMembers(Array.isArray(members) ? members : [], run).find((m) => String(m.id) === String(id)) || null;
}

function compareButton(id) {
  const host = activeHostID();
  return h('button.btn.sm.team-compare', { type: 'button', title: `对比 ${id} 的成员结果`,
    'aria-label': `对比 ${id}`, onclick: async () => {
      const { openRaceCompare } = await import('./race.js');
      openRaceCompare(id, host);
    } }, '对比');
}

export function renderTeamWorkspace(p, body, { name, renderLead, renderMember, retainMember = false, fileContext, createReportSearch }) {
  p.teamCollapsed ||= new Set();
  p.teamModelCollapsed ||= new Set();
  p.teamTimelineCollapsed ||= new Set();
  const layoutMode = normalizeTeamLayout(p.teamLayout);
  const timeline = layoutMode === 'timeline';
  const board = layoutMode === 'board';
  const flatOverview = timeline || board;
  const byModel = !flatOverview && p.teamViewMode === 'model';
  const members = teamMembers(p);
  // Use coverage from the same response as the roster, never stale detail.
  const retention = p.agent?.members ? p.agent.memberRetention : p.detail?.memberRetention;
  const retentionText = retention ? `当前保留 ${retention.retained}/${retention.total} 项任务；省略 ${retention.total - retention.retained} 项较早结束任务、${retention.omittedHistory} 个历史轮次。统计、筛选及待看结果均以当前保留任务为范围；完整记录可在任务列表查询。` : '';
  const allRows = cachedTeamTreeRows(members, p.run, p.detail?.id ?? null);
  const details = new Map((p.detail?.members || []).map((m) => [String(m.id), m]));
  // loadMember owns this cache, including valid data retained after a failed
  // same-scope refresh. Only that selected execution may fill a pruned summary.
  const scope = `${workspaceKey(activeHostID(), app.wsId)}\0${p.run}`;
  const findChild = (parent, match) => {
    for (const el of parent?.children || []) if (match(el)) return el;
    return null;
  };
  const prevWorkspace = findChild(p.body, (el) => el.classList?.contains('team-workspace'));
  const prevColumns = findChild(prevWorkspace, (el) => el.classList?.contains('team-columns'));
  const prevOutline = findChild(prevColumns, (el) => el.dataset?.key === 'team-outline');
  const previousRows = new Map(prevOutline ? [...prevOutline.querySelectorAll('.team-task, .team-worker-card, .team-tl-row')].map((el) => [el.dataset.key, el]) : []);
  const member = p.member?.scope === scope && String(p.member.id) === String(p.selected)
    && (!p.member.data || String(p.member.data.id) === String(p.selected)) ? p.member : null;
  const modelOf = (m) => memberModel(String(member?.id) === String(m.id) ? member?.data : null, m, details.get(String(m.id)));
  // Count the same latest families before applying folds or filters.
  const { running, starting, waiting } = workerCounts({ run: p.run, members });
  const lifeById = new Map();
  let historyCount = 0;
  for (const m of allRows) {
    const life = memberLifecycle(m);
    lifeById.set(m.id, life);
    if (!life) historyCount++;
  }
  const query = (p.teamQuery || '').trim().toLocaleLowerCase();
  const filter = p.teamStateFilter || 'all', filtering = !!query || filter !== 'all';
  const opened = filter === 'unopened' ? (openedResultsEntry()?.set || null) : null;
  if (filter === 'unopened' && !opened && !p.resultOpenedStorageWarned) {
    p.resultOpenedStorageWarned = true;
    toast('浏览记录未保存，结果仍会列在“待看结果”。', 'warn');
  }
  const matchesState = (m) => {
    if (filter === 'all') return true;
    const life = lifeById.get(m.id);
    // Reuse the failure filter's lifecycle boundary: running protocol warnings
    // stay running; ended failures and actionable checks join pending replies.
    const failed = m.task ? ['failed', 'crashed'].includes(m.task.state)
      || m.task.state === 'done' && ['failed', 'protocol_error'].includes(m.task.outcome) : m.status === 'error';
    return filter === 'active' && ['running', 'starting'].includes(life)
      || filter === 'attention' && (life === 'waiting' || failed || reviewStateOf(m) || flatOverview && teamBoardLane(m) === 'attention')
      || filter === 'unopened' && normalTeamResult(m) && !opened?.has(JSON.stringify(teamResultKey(activeHostID(), app.wsId, p.run, m)))
      || filter === 'waiting' && life === 'waiting' || filter === 'queued' && life === 'queued'
      || filter === 'blocked' && m.task?.state === 'done' && m.task.outcome === 'blocked' && !m.task.autoPending && !m.task.autoNext
      || filter === 'failed' && failed;
  };
  // Resolve the real hierarchy before filtering. Keep ancestors of a matching
  // row, so searching or folding history never invents a different parent.
  const kept = new Set(), matched = new Set(), askMatches = new Map();
  // Consuming a match never removes the row under the keyboard. The next
  // navigation/commit can drop it once focus has left, without selecting B.
  const focused = filter === 'unopened' && p.body.contains(document.activeElement) ? document.activeElement : null;
  const focusedRow = focused?.closest('.team-task, .team-worker-card, .team-tl-row')?.dataset.key
    || focused?.closest('.team-model-group, .team-tl-phase')?.dataset.heldRow;
  const lineage = [];
  for (const m of allRows) {
    lineage.length = Math.max(0, m.treeDepth - 1);
    lineage[m.treeDepth - 1] = m;
    const search = query ? teamMemberMatch(m, query, modelOf(m)) : { askMatch: '' };
    const match = search && matchesState(m) && (flatOverview || lifeById.get(m.id) || p.teamHistoryOpen || filtering);
    if (!match && focusedRow !== 'member:' + m.id) continue;
    if (match) matched.add(m.id);
    if (match && search.askMatch) askMatches.set(m.id, search.askMatch);
    if (byModel || flatOverview) continue;
    kept.add(m.id);
    for (let d = m.treeDepth - 2; d >= 0; d--) {
      const ancestor = lineage[d];
      if (!ancestor || kept.has(ancestor.id)) break;
      kept.add(ancestor.id);
    }
  }
  const collapsed = filtering ? new Set() : p.teamCollapsed;
  // The resolved tree already has the ancestry needed to hide folded branches.
  let hiddenBelow = collapsed.has(teamRootKey(p.run)) ? 0 : Infinity;
  const rows = allRows.filter((m) => {
    if (byModel || flatOverview) return matched.has(m.id) || focusedRow === 'member:' + m.id;
    if (m.treeDepth > hiddenBelow) return false;
    hiddenBelow = collapsed.has(m.key) ? m.treeDepth : Infinity;
    return kept.has(m.id);
  });
  const groups = byModel ? teamModelGroups(rows, modelOf) : [];
  const reportSearch = p.teamReportSearch?.current() ? p.teamReportSearch : null;
  const search = reportSearch ? reportSearch.input() : h('input.text.team-search', { key: 'team-search', type: 'search', value: p.teamQuery || '', placeholder: '搜索任务、模型、负责人或问题/阻塞正文',
    'aria-label': '搜索团队任务', dataset: { key: 'team-search' }, oninput: (e) => { p.teamQuery = e.currentTarget.value; p.renderSummary(); },
    oncompositionstart: () => { p.teamSearchComposing = true; }, oncompositionend: (e) => { p.teamSearchComposing = false; p.teamQuery = e.currentTarget.value; p.renderSummary(); } });
  const stateFilter = h('select.text.team-state-filter', { 'aria-label': '筛选团队任务状态', dataset: { key: 'team-state-filter' },
    hidden: !!reportSearch,
    title: filter === 'unopened' ? '本地尚未打开过的最新正常完成执行；打开不表示验收'
      : filter === 'blocked' ? '已结束且汇报受阻、需要人工处理的最新任务'
      : filter === 'attention' ? '待回复、执行失败或待处理复核的最新任务，保留真实父级路径'
      : filter === 'active' ? '进行中包含运行中和启动中，不含排队中或待回复' : undefined,
    'aria-description': filter === 'unopened' ? '本地尚未打开过的最新正常完成执行；打开不表示验收'
      : filter === 'blocked' ? '已结束且汇报受阻、需要人工处理的最新任务'
      : filter === 'attention' ? '待回复、执行失败或待处理复核的最新任务，保留真实父级路径'
      : filter === 'active' ? '进行中包含运行中和启动中，不含排队中或待回复' : undefined,
    onchange: (e) => { p.teamStateFilter = e.currentTarget.value; p.renderSummary(); } },
  [['all', '全部状态'], ['attention', '需关注'], ['unopened', '待看结果'], ['active', '进行中'], ['waiting', '待回复'], ['blocked', '受阻'], ['failed', '失败'], ['queued', '排队中']]
    .map(([value, label]) => h('option', { value, selected: filter === value }, label)));
  const setLayout = (layout) => {
    const current = layoutMode;
    if (layout === current) return;
    const outline = p.body.querySelector('[data-key="team-outline"]');
    const positions = p.teamLayoutScroll ||= {};
    positions[current] = { top: outline.scrollTop, left: outline.scrollLeft };
    p.teamLayout = layout;
    p.renderSummary();
    const next = p.body.querySelector('[data-key="team-outline"]'), saved = positions[layout] || { top: 0, left: 0 };
    if (next) { next.scrollTop = saved.top; next.scrollLeft = saved.left; }
  };
  const layoutButton = (layout, label) => h('button.ov-view', { type: 'button', key: 'layout:' + layout,
    dataset: { key: 'team-layout-' + layout, layout }, 'aria-pressed': String(layoutMode === layout),
    title: layout === 'timeline' ? '按并发时间轴与阶段查看各 Agent 进度与耗时'
      : layout === 'board' ? '按真实执行状态分列；状态由记录自动更新' : '保留现有层级/模型列表',
    onclick: () => setLayout(layout) }, label);
  const layoutSwitch = h('div.ov-view-switch.team-layout-switch', { role: 'group', 'aria-label': '团队视图' },
    layoutButton('timeline', '时间线'), layoutButton('board', '看板'), layoutButton('list', '列表'));
  const viewMode = h('select.text.team-view-mode', { 'aria-label': '团队任务分类', dataset: { key: 'team-view-mode' }, hidden: flatOverview || !!reportSearch,
    title: '按层级查看真实父子关系，或按记录的模型分类', onchange: (e) => {
      const outline = p.body.querySelector('[data-key="team-outline"]');
      const top = outline.scrollTop;
      const positions = p.teamViewScroll ||= {};
      positions[byModel ? 'model' : 'tree'] = top;
      p.teamViewMode = e.currentTarget.value;
      p.renderSummary();
      outline.scrollTop = positions[p.teamViewMode] ?? top;
    } }, [['tree', '按层级'], ['model', '按模型']].map(([value, label]) => h('option', { value, selected: byModel === (value === 'model') }, label)));
  const toolbar = h('div.team-toolbar', h('div.team-heading', h('h2', '团队'), h('span.team-count.running', { hidden: !running }, `${running} 运行中`),
    h('span.team-count.starting', { hidden: !starting }, `${starting} 启动中`),
    h('span.team-count.waiting', { hidden: !waiting }, `${waiting} 待回复`),
    retention ? h('span.team-count', { title: retentionText, 'aria-label': retentionText, dataset: { key: 'team-retention' } },
      `已显示 ${retention.retained}/${retention.total} · 历史裁剪 ${retention.omittedHistory}`) : ''), h('span.team-count.team-compact-count', {
    role: 'img', title: `团队任务 ${allRows.length} 个，${running} 运行中，${starting} 启动中，${waiting} 待回复${retentionText ? '。' + retentionText : ''}`,
    'aria-label': `团队任务 ${allRows.length} 个，${running} 运行中，${starting} 启动中，${waiting} 待回复${retentionText ? '。' + retentionText : ''}`, dataset: { key: 'team-compact-count' },
  }, `×${allRows.length}${retention ? '*' : ''}`), h('div.team-filters', layoutSwitch, search,
    h('button.btn.sm', { type: 'button', dataset: { key: 'team-report-mode' }, 'aria-pressed': String(!!reportSearch),
      onclick: () => {
        if (reportSearch) reportSearch.close();
        else p.teamReportSearch = createReportSearch();
        p.renderSummary();
        p.body.querySelector('[data-key="' + (p.teamReportSearch ? 'team-report-query' : 'team-search') + '"]')?.focus();
      } }, reportSearch ? '返回任务搜索' : '汇报与文件'),
    stateFilter, viewMode));
  const outlineCls = timeline ? '.team-timeline-wrap' : board ? '.team-board-wrap' : '';
  const outlineLabel = timeline ? '多 Agent 并发时间线' : board ? 'worker 执行状态看板' : '任务大纲';
  const list = h('div.team-outline' + outlineCls, { role: flatOverview ? 'region' : 'tree',
    'aria-label': outlineLabel, dataset: { key: 'team-outline', layout: layoutMode } });
  const navigation = [null];
  const open = (id) => { if (id === null) p.back(); else p.openMember(id, { askQuery: askMatches.has(id) ? query : '' }); };
  const selectedRecord = members.find((r) => String(r.id) === String(p.selected)) || member?.data;
  const isSelected = (m) => String(p.selected) === String(m.id) || m.task && selectedRecord?.task
    && (m.task.taskID || m.task.id) === (selectedRecord.task.taskID || selectedRecord.task.id);
  const selectionVisible = p.selected === null || rows.some((m) => isSelected(m)
    && (!byModel || !groups.some((g) => p.teamModelCollapsed.has(g.key) && g.members.includes(m))));
  const focusEntry = (entry) => {
    const group = groups.includes(entry);
    if (!group) open(entry?.id ?? null);
    const key = group ? entry.key : entry === null ? 'team-lead' : 'member:' + entry.id;
    const target = p.body.querySelector(`[data-key="${CSS.escape(key)}"]`);
    target?.focus({ preventScroll: true });
    target?.scrollIntoView({ block: 'nearest', inline: 'nearest' });
  };
  const navigate = (e, entry) => {
    const current = navigation.indexOf(entry);
    const at = e.key === 'ArrowDown' ? Math.min(current + 1, navigation.length - 1)
      : e.key === 'ArrowUp' ? Math.max(current - 1, 0)
      : e.key === 'Home' ? 0 : e.key === 'End' ? navigation.length - 1 : null;
    if (at === null) return false;
    e.preventDefault(); focusEntry(navigation[at]); return true;
  };
  const toggle = (m, collapse) => {
    const key = teamNodeKey(p.run, m.id);
    if (collapse ?? !p.teamCollapsed.has(key)) p.teamCollapsed.add(key); else p.teamCollapsed.delete(key);
    p.renderSummary();
  };
  const row = (m) => {
    const lead = m === null, id = lead ? null : m.id, label = lead ? name : nameOf(m);
    const state = lead ? { text: 'Lead', tone: '' } : stateOf(m);
    const report = !lead && state.tone === 'running' && m.task?.outcome === 'protocol_error' ? reportBadge(m.task) : null;
    const stateLabel = state.text + (report ? '，汇报异常' : '');
    const reportTitle = report ? `${stateLabel}：${report.text}`
      : !lead && reviewStateOf(m) ? `${stateLabel}：打开成员详情处理复核` : undefined;
    const model = lead ? memberModel(p.detail, p.agent) : modelOf(m);
    const selected = lead ? p.selected === null : isSelected(m);
    const held = !lead && focusedRow === 'member:' + id && !matched.has(id);
    const context = !lead && filtering && !matched.has(id) && !held;
    const key = lead ? 'team-lead' : 'member:' + id;
    const askMatch = askMatches.get(id) || '';
    const task = lead ? null : details.get(String(id))?.task || m.task;
    const guard = guardBadge(task), mutation = mutationLine(task);
    const findings = [guard, mutation].filter(Boolean);
    const el = memoChildren(h('div.team-task', { key, role: 'treeitem', tabindex: selected || lead && !selectionVisible ? '0' : '-1',
      'aria-level': lead ? '1' : byModel ? '2' : String(m.treeDepth + 1), 'aria-selected': String(selected),
      'aria-expanded': !byModel && !lead && m.hasChildren ? String(!collapsed.has(teamNodeKey(p.run, id))) : undefined,
      'aria-label': `${label}，${stateLabel}${findings.map(x => '，' + x.text).join('')}，模型：${model}${lead ? '' : '，' + ownerOf(m)}${context ? '，父级路径，不计入匹配' : held ? '，当前焦点暂保留，不计入匹配' : ''}${askMatch ? '，' + askMatch : ''}`, title: reportTitle, dataset: { key },
      style: { paddingInlineStart: `${10 + (lead || byModel ? 0 : m.treeDepth - 1) * 16}px` },
      onclick: () => open(id), onkeydown: (e) => {
        if (e.isComposing || e.keyCode === 229 || e.target !== e.currentTarget) return;
        if (navigate(e, m)) return;
        if (!byModel && e.key === 'ArrowRight' && m?.hasChildren && !filtering) { e.preventDefault(); toggle(m, false); }
        else if (!byModel && e.key === 'ArrowLeft' && m?.hasChildren && !filtering && !collapsed.has(teamNodeKey(p.run, id))) { e.preventDefault(); toggle(m, true); }
        else if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); focusEntry(m); }
      } }), previousRows.get(key), JSON.stringify([scope, key, 'list', label, state, report, reportTitle, model, askMatch, findings,
        lead ? null : [ownerOf(m), m.familyName, m.hasChildren], byModel, filtering, context, p.teamCollapsed.has(teamNodeKey(p.run, id))]), () => [
    !byModel && !lead && m.hasChildren && !filtering ? h('button.team-disclosure', { type: 'button', tabindex: '-1',
      'aria-label': `${p.teamCollapsed.has(teamNodeKey(p.run, id)) ? '展开' : '收起'} ${label}`, 'aria-expanded': String(!p.teamCollapsed.has(teamNodeKey(p.run, id))),
      onclick: (e) => { e.stopPropagation(); toggle(m); } }, p.teamCollapsed.has(teamNodeKey(p.run, id)) ? '▸' : '▾') : h('span.team-disclosure', { 'aria-hidden': 'true' }, lead ? '◉' : !byModel && m.hasChildren ? '▾' : '·'),
    h('span.team-task-copy', h('span.team-task-name', { title: !lead && m.familyName && m.familyName !== label ? `原任务：${m.familyName}` : undefined }, label), h('span.team-task-meta', h('span.team-task-state.' + state.tone, state.text,
      report ? '\u00a0' : null, report ? h('span.team-task-state.' + report.tone, { title: reportTitle, 'aria-hidden': 'true', dataset: { teamReportWarning: 'true' } }, '!') : null),
      context ? h('span.team-task-path', '父级路径') : null,
      model === '模型未知' ? null : h('span.team-task-model', { title: '模型：' + model }, model),
      !lead && ownerOf(m) !== label ? h('span.team-task-owner', ownerOf(m)) : null),
      ...findings.map(x => h('span.team-task-finding.team-task-state.' + x.tone, { title: x.title }, x.text)),
      askMatch ? h('span.team-task-match', askMatch) : null)]);
    return el;
  };
  const emptyRows = () => h('p.team-empty', filtering ? '没有匹配任务' : p.loading ? '正在补充团队信息…' : flatOverview ? '当前没有执行记录' : '当前没有执行中的任务',
    filtering ? ' ' : null,
    filtering ? h('button.btn.sm', { type: 'button', dataset: { key: 'team-filter-reset' }, onclick: () => {
      p.teamQuery = ''; p.teamStateFilter = 'all';
      p.body.querySelector('[data-key="team-search"]').value = '';
      p.body.querySelector('[data-key="team-state-filter"]').value = 'all';
      p.renderSummary();
      p.body.querySelector('[data-key="team-search"]').focus({ preventScroll: true });
    } }, '恢复全部') : null);
  if (reportSearch) {
    list.className = 'team-outline';
    list.setAttribute('role', 'region');
    list.setAttribute('aria-label', '汇报与文件搜索');
    list.append(reportSearch.render(fileContext));
  } else if (timeline) {
    const nowTick = Math.floor(Date.now() / 1000) * 1000;
    const tl = buildTeamTimeline({
      run: p.run, name, detail: p.detail, agent: p.agent, rows,
      detailsMap: details, lifeById, stateOf, modelOf, ownerOf, now: nowTick,
    });
    const navEntries = [null];
    for (const g of tl.groups) {
      if (!p.teamTimelineCollapsed.has(g.key)) {
        for (const it of g.items) navEntries.push(it.m);
      }
    }
    const navigateTimeline = (e, entry) => {
      const current = navEntries.indexOf(entry);
      if (current < 0) return false;
      const at = e.key === 'ArrowDown' ? Math.min(current + 1, navEntries.length - 1)
        : e.key === 'ArrowUp' ? Math.max(current - 1, 0)
        : e.key === 'Home' ? 0 : e.key === 'End' ? navEntries.length - 1 : null;
      if (at === null) return false;
      e.preventDefault(); focusEntry(navEntries[at]); return true;
    };
    const gridlines = () => h('span.team-tl-grid', { 'aria-hidden': 'true' },
      ...(tl.range.ticks.length ? tl.range.ticks : [{ pct: 0 }, { pct: 25 }, { pct: 50 }, { pct: 75 }, { pct: 100 }]).map(() => h('i')));
    const leadModel = memberModel(p.detail, p.agent);
    const leadSelected = p.selected === null;
    const timelineSelectionVisible = leadSelected || navEntries.some((entry) => entry && isSelected(entry));
    const leadBarLabel = [tl.leadBar.stateText, tl.leadBar.durationText].filter(Boolean).join(' · ');
    const leadRow = memoChildren(h('div.team-tl-row.team-tl-lead' + (leadSelected ? '.is-selected' : ''), {
      key: 'team-lead', role: 'button', tabindex: leadSelected || !timelineSelectionVisible ? '0' : '-1',
      'aria-label': `Lead · ${name}${leadBarLabel ? '，' + leadBarLabel : ''}${leadSelected ? '，当前已选中' : ''}`,
      dataset: { key: 'team-lead', selected: leadSelected ? 'true' : 'false' },
      onclick: () => open(null),
      onkeydown: (e) => {
        if (e.isComposing || e.keyCode === 229 || e.target !== e.currentTarget) return;
        if (navigateTimeline(e, null)) return;
        if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); focusEntry(null); }
      },
    }), previousRows.get('team-lead'), JSON.stringify([scope, 'team-lead', 'timeline', name, leadModel, tl.leadBar.leftPct, tl.leadBar.widthPct, leadBarLabel, tl.leadBar.live, tl.range.hasLive]), () => [
      h('div.team-tl-name',
        h('span.team-agent-dot', { 'aria-hidden': 'true', dataset: { state: tl.leadBar.live ? 'running' : 'lead' } }),
        h('span.team-tl-label', 'Lead · ' + name),
        leadModel && leadModel !== '模型未知' ? h('span.team-tl-model', { title: leadModel }, leadModel) : null),
      h('div.team-tl-lane',
        h('div.team-tl-track',
          gridlines(),
          h('span.team-agent-bar', {
            dataset: { state: tl.leadBar.live ? 'lead-live' : 'lead', timed: String(tl.leadBar.hasTime) },
            style: tl.leadBar.hasTime ? { '--bar-left': `${tl.leadBar.leftPct}%`, '--bar-width': `${tl.leadBar.widthPct}%` } : { width: '100%' },
            title: leadBarLabel,
          }, h('span.team-tl-bar-text', leadBarLabel)),
          tl.range.hasLive ? h('span.team-agent-now', { 'aria-hidden': 'true' }) : null)),
    ]);

    const axis = h('div.team-tl-axis', { key: 'team-tl-axis' },
      h('div.team-tl-axis-head', `Workflow / Agent (${rows.length})`),
      h('div.team-tl-ticks',
        ...(tl.range.ticks.length
          ? tl.range.ticks.map((t) => h('span.team-tl-tick' + (t.live ? '.is-now' : ''), t.label))
          : [h('span.team-tl-tick', '时间轴')])));

    const tlBody = h('div.team-tl-body', { key: 'team-timeline', dataset: { key: 'team-timeline' } }, leadRow);
    for (const g of tl.groups) {
      const held = g.items.some((it) => focusedRow === 'member:' + it.id && !matched.has(it.id));
      const folded = p.teamTimelineCollapsed.has(g.key);
      tlBody.append(h('button.team-tl-phase', {
        type: 'button', key: 'phase:' + g.key, 'aria-expanded': String(!folded),
        dataset: { key: 'phase:' + g.key, ...(held ? { heldRow: focusedRow } : {}) },
        onclick: () => {
          if (folded) p.teamTimelineCollapsed.delete(g.key); else p.teamTimelineCollapsed.add(g.key);
          p.renderSummary();
        },
      }, h('span.team-tl-phase-caret', { 'aria-hidden': 'true' }, folded ? '▸' : '▾'),
      h('span.team-tl-phase-title', g.title),
      g.meta ? h('span.team-tl-phase-meta', g.meta) : null));
      if (folded) continue;
      for (const it of g.items) {
        const m = it.m, selected = isSelected(m), key = 'member:' + it.id;
        const askMatch = askMatches.get(it.id) || '';
        const barSummary = [it.durationText || it.state.text, it.changesCount ? `改 ${it.changesCount} 文件` : '', it.activityText && !it.changesCount ? it.activityText : ''].filter(Boolean).join(' · ');
        const aria = [it.label, it.state.text, it.durationText, `${it.owner}，模型：${it.model}`, it.activityText, askMatch].filter(Boolean).join('，');
        const indent = Math.min(3, Math.max(0, (it.treeDepth || 1) - 1)) * 12;
        const tlRow = memoChildren(h('div.team-tl-row', {
          key, role: 'button', tabindex: selected ? '0' : '-1',
          'aria-current': selected ? 'true' : undefined, 'aria-label': aria,
          dataset: { key, execution: String(m.task?.id || it.id), state: it.barState },
          title: [it.label, `${it.state.text}${it.durationText ? ' · ' + it.durationText : ''}`, it.activityText].filter(Boolean).join('\n'),
          onclick: () => open(it.id),
          onkeydown: (e) => {
            if (e.isComposing || e.keyCode === 229 || e.target !== e.currentTarget) return;
            if (navigateTimeline(e, m)) return;
            if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); focusEntry(m); }
          },
        }), previousRows.get(key), JSON.stringify([scope, it.id, 'timeline', it.label, it.model, it.owner, it.barState, it.state.text, it.leftPct, it.widthPct, it.hasTime, barSummary, askMatch, indent, tl.range.hasLive]), () => [
          h('div.team-tl-name', { style: indent ? { paddingInlineStart: `${14 + indent}px` } : undefined },
            h('span.team-agent-dot', { 'aria-hidden': 'true', dataset: { state: it.barState } }),
            h('span.team-tl-label', it.label),
            it.model && it.model !== '模型未知' ? h('span.team-tl-model', { title: it.model }, it.model) : null),
          h('div.team-tl-lane',
            h('div.team-tl-track',
              gridlines(),
              h('span.team-agent-bar', {
                dataset: { state: it.barState, timed: String(it.hasTime) },
                style: it.hasTime ? { '--bar-left': `${it.leftPct}%`, '--bar-width': `${it.widthPct}%` } : { width: '100%' },
              }, h('span.team-tl-bar-text', barSummary || it.state.text)),
              askMatch ? h('span.team-task-match.team-tl-match', askMatch) : null,
              tl.range.hasLive ? h('span.team-agent-now', { 'aria-hidden': 'true' }) : null)),
        ]);
        tlBody.append(tlRow);
      }
    }
    if (filtering) list.append(h('div.team-outline-label', { role: 'status', dataset: { key: 'team-match-count' } }, `匹配 ${matched.size} 个任务`));
    if (tl.stats.totalSpanText || tl.stats.totalTokensText || tl.stats.totalChanges) {
      list.append(h('div.team-tl-summary', { key: 'team-tl-summary' },
        tl.stats.doneCount ? h('span.team-count.complete', `✓ ${tl.stats.doneCount} 已完成`) : null,
        tl.stats.failedCount ? h('span.team-count.failed', `▲ ${tl.stats.failedCount} 失败`) : null,
        tl.stats.totalSpanText ? h('span.team-tl-stat', `总跨度 ${tl.stats.totalSpanText}`) : null,
        tl.stats.totalTokensText ? h('span.team-tl-stat', `${tl.stats.totalTokensText} tok`) : null,
        tl.stats.totalChanges ? h('span.team-tl-stat', `改 ${tl.stats.totalChanges} 文件`) : null));
    }
    list.append(axis, tlBody);
    if (!rows.length) list.append(emptyRows());
  } else if (board) {
    const parentById = new Map(), lineage = [];
    for (const m of allRows) {
      lineage.length = Math.max(0, m.treeDepth - 1);
      parentById.set(String(m.id), lineage.at(-1) || null);
      lineage[m.treeDepth - 1] = m;
    }
    const byLane = new Map(TEAM_BOARD_LANES.map((lane) => [lane.key, []]));
    for (const m of rows) byLane.get(teamBoardLane(m))?.push(m);
    const lanes = TEAM_BOARD_LANES.map((lane) => ({ ...lane, members: byLane.get(lane.key) }));
    const firstCard = lanes.find((lane) => lane.members.length)?.members[0] || null;
    const navigateBoard = (e, m) => {
      const laneIndex = lanes.findIndex((lane) => lane.members.includes(m));
      if (laneIndex < 0) return false;
      const lane = lanes[laneIndex], index = lane.members.indexOf(m);
      let target = null;
      if (e.key === 'ArrowDown') target = lane.members[Math.min(index + 1, lane.members.length - 1)];
      else if (e.key === 'ArrowUp') target = lane.members[Math.max(index - 1, 0)];
      else if (e.key === 'Home') target = lane.members[0];
      else if (e.key === 'End') target = lane.members.at(-1);
      else if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
        const step = e.key === 'ArrowRight' ? 1 : -1;
        for (let i = laneIndex + step; i >= 0 && i < lanes.length; i += step) {
          if (!lanes[i].members.length) continue;
          target = lanes[i].members[Math.min(index, lanes[i].members.length - 1)];
          break;
        }
      }
      if (!target) return false;
      e.preventDefault(); focusEntry(target); return true;
    };
    const workerCard = (m, lane) => {
      const id = m.id, label = nameOf(m), state = stateOf(m), selected = isSelected(m);
      const askMatch = askMatches.get(id) || '';
      const badge = m.task?.outcome && m.task.outcome !== 'reported_done' ? reportBadge(m.task) : null;
      const report = badge?.text === state.text ? null : badge;
      const model = modelOf(m), owner = ownerOf(m), progress = teamBoardProgress(m);
      // A fallback status is already visible above; distinct findings and
      // progress keep their full text, including in the accessible name.
      const progressText = [state.text, report?.text].includes(progress.text) ? '' : progress.text;
      const parent = parentById.get(String(id)), role = m.task?.role || m.role || '';
      const level = `L${m.treeDepth || m.depth || 1}` + (role ? ` · ${role}` : '');
      const round = m.task?.rounds > 1 ? `第 ${m.task.round}/${m.task.rounds} 轮` : '';
      const reported = normalTeamResult(m);
      const aria = [label, state.text, report?.text, reported && '未验收，未合并', `${owner}，模型：${model}`,
        `${level}${parent ? '，上级：' + nameOf(parent) : ''}`, round, progressText, askMatch].filter(Boolean).join('，');
      return memoChildren(h('article.ov-ws-card.team-worker-card', {
        key: 'member:' + id, tabindex: selected || firstCard === m ? '0' : '-1', role: 'listitem',
        'aria-current': selected ? 'true' : undefined, 'aria-label': aria,
        title: m.task?.id ? `执行：${m.task.id}${badge?.title ? '\n' + badge.title : ''}` : undefined,
        dataset: { key: 'member:' + id, execution: String(m.task?.id || id), lane: lane.key },
        onclick: () => open(id), onkeydown: (e) => {
          if (e.isComposing || e.keyCode === 229 || e.target !== e.currentTarget) return;
          if (navigateBoard(e, m)) return;
          if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); focusEntry(m); }
        },
      }), previousRows.get('member:' + id), JSON.stringify([scope, id, 'board', label, m.familyName, state, badge, model, owner, askMatch,
        m.task?.profile || m.profile || owner, m.task?.engine || m.engine, level, parent && nameOf(parent), m.parentUnrecorded, round, progress, reported]), () => [
        h('span.ov-ws-open.team-worker-name', {
          title: m.familyName && m.familyName !== label ? `原任务：${m.familyName}` : label,
        }, label),
        h('div.team-worker-status', h('span.team-task-state.' + state.tone, { title: badge?.text === state.text ? badge.title : undefined }, state.text),
          report ? h('span.team-worker-flag.' + report.tone, { title: report.title }, report.text) : null,
          round ? h('span.team-worker-round', round) : null),
        progressText ? h('div.team-worker-progress.' + progress.tone, { title: progressText }, progressText) : null,
        reported ? h('div.team-worker-result', '未验收 · 未合并') : null,
        h('div.team-worker-meta', h('span.team-worker-cli', { title: owner }, cliLogo(m.task?.profile || m.profile || owner, m.task?.engine || m.engine), h('span', owner)),
          h('span.team-worker-level', { title: `${level}；${parent ? `上级：${nameOf(parent)}` : m.parentUnrecorded ? '未记录可确认的父级' : '直属 Lead'}` }, level),
          h('span.team-worker-model', { title: '模型：' + model }, model)),
        askMatch ? h('span.team-task-match', askMatch) : null]);
    };
    const boardEl = h('div.ov-board.team-board', { key: 'team-board', dataset: { key: 'team-board' }, 'aria-label': 'worker 执行状态看板' },
      lanes.map((lane) => h('section.ov-lane.team-lane', { key: 'lane:' + lane.key, dataset: { lane: lane.key },
        'aria-label': `${lane.label}，${lane.members.length} 个执行` },
        h('div.ov-lane-head', h('span.ov-lane-dot', { 'aria-hidden': 'true' }), h('h3', lane.label), h('span.ov-lane-count', String(lane.members.length))),
        h('div.ov-lane-cards', { role: 'list', 'aria-label': lane.label },
          lane.members.length ? lane.members.map((m) => workerCard(m, lane)) : h('p.ov-lane-empty', lane.empty)))));
    list.append(h('button.btn.sm.team-board-lead', { key: 'team-lead', type: 'button', dataset: { key: 'team-lead' },
      title: '打开 Lead 与团队总览', onclick: () => open(null), onkeydown: (e) => {
        if (e.key === 'ArrowDown' && firstCard) { e.preventDefault(); focusEntry(firstCard); }
      } }, 'Lead · ' + name));
    if (filtering) list.append(h('div.team-outline-label', { role: 'status', dataset: { key: 'team-match-count' } }, `匹配 ${matched.size} 个任务`));
    list.append(boardEl);
    if (!rows.length) list.append(emptyRows());
  } else {
    list.append(row(null));
    if (filtering) list.append(h('div.team-outline-label', { role: 'status', dataset: { key: 'team-match-count' } }, `匹配 ${matched.size} 个任务`));
    else if (byModel || rows.some(m => lifeById.get(m.id))) list.append(h('div.team-outline-label', '当前任务'));
    if (byModel) {
      for (const group of groups) {
        const held = group.members.some((m) => focusedRow === 'member:' + m.id && !matched.has(m.id));
        const folded = p.teamModelCollapsed.has(group.key);
        const fold = (collapse = !folded) => {
          if (collapse) p.teamModelCollapsed.add(group.key); else p.teamModelCollapsed.delete(group.key);
          p.renderSummary();
        };
        navigation.push(group);
        list.append(h('button.team-model-group', { type: 'button', key: group.key, role: 'treeitem', tabindex: '-1',
          'aria-level': '1', 'aria-expanded': String(!folded), title: group.title, dataset: { key: group.key, ...(held ? { heldRow: focusedRow } : {}) },
          onclick: () => fold(), onkeydown: (e) => {
            if (e.isComposing || e.keyCode === 229 || e.target !== e.currentTarget || navigate(e, group)) return;
            if (['ArrowLeft', 'ArrowRight', 'Enter', ' '].includes(e.key)) {
              e.preventDefault(); fold(e.key === 'ArrowLeft' ? true : e.key === 'ArrowRight' ? false : !folded);
            }
          } }, h('span', { 'aria-hidden': 'true' }, folded ? '▸' : '▾'), h('span.team-model-label', `${group.label} ×${group.members.filter((m) => matched.has(m.id)).length}`)));
        if (!folded) for (const m of group.members) { navigation.push(m); list.append(row(m)); }
      }
    } else {
      let historyLabel = false;
      const components = teamOutlineComponents(rows, lifeById);
      // Navigation and visual order must agree after prioritizing current roots.
      rows.length = 0;
      for (const comp of components) {
        if (!historyLabel && comp.prio === 4 && comp.members[0].treeDepth === 1) {
          list.append(h('div.team-outline-label', '历史任务'));
          historyLabel = true;
        }
        let parent = list;
        if (comp.race) {
          const label = `同题对比 ${comp.race}`, key = 'race:' + comp.race;
          parent = h('div.team-race', { key, role: 'group', 'aria-label': label, dataset: { key } },
            h('div.team-race-head', h('span', '同题对比', h('small', ` · ${comp.roots} 人`)),
              compareButton(comp.race)), h('div.team-race-id', { title: comp.race }, comp.race));
          list.append(parent);
        }
        for (const m of comp.members) {
          rows.push(m);
          navigation.push(m);
          parent.append(row(m));
        }
      }
    }
    if (!rows.length) list.append(emptyRows());
    if (historyCount && !filtering) list.append(h('button.team-history-toggle', { type: 'button', 'aria-expanded': String(!!p.teamHistoryOpen),
      dataset: { key: 'team-history' }, onclick: () => { p.teamHistoryOpen = !p.teamHistoryOpen; p.renderSummary(); } },
    `${p.teamHistoryOpen ? '收起' : '展开'}已完成历史 · ${historyCount}`));
  }
  const detail = h('section.team-selection', { role: 'region', tabindex: '-1', 'aria-label': '选中成员详情', dataset: { key: 'team-selection' } });
  if (p.selected === null && p.detailError) detail.append(h('div.team-load-error', { role: 'status' }, '会话详情读取失败：' + p.detailError,
    h('button.btn.sm', { type: 'button', onclick: () => p.load() }, '重试')));
  const memberError = member?.error ? h('div.team-load-error', { key: 'team-load-error', role: 'status' }, '成员详情读取失败：' + member.error,
    h('button.btn.sm', { type: 'button', onclick: () => p.loadMember(p.selected) }, '重试')) : null;
  const selected = selectedRecord;
  if (p.selected === null) renderLead(detail);
  else if (selected) {
    const loaded = member;
    const rec = loaded?.data || selected;
    const selectionKey = teamNodeKey(p.run, selected.id);
    const raceID = selected.task?.race?.id;
    const executionID = selected.task?.id ? String(selected.task.id) : '';
    const titleText = nameOf(selected);
    const st = stateOf(selected);
    const ownerText = ownerOf(selected);
    const modelText = modelOf(selected);
    const detMeta = details.get(String(selected.id));
    const startMs = firstTimelineMs(rec.started, selected.started, detMeta?.started, selected.task?.started);
    const endMs = firstTimelineMs(rec.ended, selected.ended, detMeta?.ended, selected.task?.ended);
    const durText = Number.isFinite(startMs) && Number.isFinite(endMs) && endMs >= startMs
      ? `耗时 ${formatTimelineSpan(endMs - startMs)}`
      : (Number.isFinite(startMs) ? `开始于 ${formatStepClock(startMs)}` : '');
    const wfPhase = [rec.workflow || selected.workflow || detMeta?.workflow, rec.phase || selected.phase || detMeta?.phase].filter(Boolean).join(' · ');
    const tokText = formatCompactTokens(rec.usage || detMeta?.usage || selected.usage);
    const chCount = Array.isArray(rec.changes) ? rec.changes.length
      : (typeof detMeta?.changes === 'number' ? detMeta.changes : (typeof selected.changes === 'number' ? selected.changes : 0));
    const kpiParts = [
      durText,
      wfPhase,
      tokText ? `${tokText} tok` : '',
      chCount > 0 ? `改 ${chCount} 文件` : '',
    ].filter(Boolean);
    detail.append(h('div.team-detail-heading', { key: 'team-detail-heading' }, h('h2', titleText),
      h('div.team-detail-meta', h('span.team-task-state.' + st.tone, st.text),
        h('span.team-eyebrow', h('span.team-task-owner', ownerText), ' · ', h('span.team-task-model', modelText)),
        raceID ? compareButton(raceID) : null,
        executionID ? h('span.team-detail-id', h('span.team-detail-id-text', executionID),
          h('button.icon-btn.team-id-copy', { type: 'button', title: '复制执行 ID', 'aria-label': `复制执行 ID ${executionID}`,
            onclick: (e) => { e.stopPropagation(); copyText(executionID, `已复制执行 ID：${executionID}`); } }, icon('copy'))) : null),
      kpiParts.length ? h('div.team-detail-kpis', ...kpiParts.map((text) => h('span.team-detail-kpi', text))) : null));
    if (memberError) detail.append(memberError);
    // Feed summaries remain current even when the full member read fails.
    // Only the response-owned goal, process and result below are retained.
    const ask = memberAsk(selected);
    const recentAction = ask || selected.task?.progress || rec.activity || rec.now || '暂无动作记录';
    detail.append(h('section.team-detail-section', { key: 'team-detail-ask', ...(ask ? { dataset: { key: 'team-member-ask', member: String(selected.id) } } : {}) },
      h('h3', '最近动作'), h('p', recentAction)));
    const hasHierarchyNote = Boolean(allRows.find((r) => r.id === selected.id)?.parentUnrecorded || selected.parentId == null);
    if (hasHierarchyNote) detail.append(h('details.team-detail-note', { key: 'hierarchy:' + selectionKey, dataset: { key: 'hierarchy:' + selectionKey } },
      h('summary', { dataset: { key: 'hierarchy-summary:' + selectionKey } }, '层级信息'), '这条记录未提供可确认的父级，未推断父节点。'));
    const content = h('div.asp-member-content', { key: 'member-content:' + (++memberContentKeySeq), dataset: { key: 'member-content' } });
    detail.append(content);
    if (!retainMember) {
      if (loaded?.data) renderMember(content);
      else content.append(h('p.team-detail-note', '过程、改动与结果', loaded?.loading || p.loading ? '正在补充…' : ''),
        h('button.btn.sm', { type: 'button', onclick: () => p.loadMember(p.selected) }, '读取完整详情'));
      content.append(h('details.team-detail-note.team-member-goal', { dataset: { key: 'goal:' + selectionKey } },
        h('summary', { dataset: { key: 'goal-summary:' + selectionKey } }, '完整目标与原始指令', rec.assignedTask ? h('span.count-pill', rec.assignedTask) : null),
        h('p', rec.assigned || rec.dispatch || (loaded?.data ? '未记录任务说明' : '任务说明尚未加载'))));
    }
    const older = members.filter((m) => m.id !== selected.id && m.task && selected.task && (m.task.taskID || m.task.id) === (selected.task.taskID || selected.task.id));
    const olderSorted = older.length ? older.sort((a, b) => (b.task.round || 0) - (a.task.round || 0)) : [];
    const olderSummary = olderSorted.map((m) => [m.id, m.task.round, nameOf(m), stateOf(m).text]);
    if (olderSorted.length) detail.append(h('details.team-round-history', { key: 'round-history:' + selectionKey, dataset: { key: 'round-history:' + selectionKey } },
      h('summary', { dataset: { key: 'round-history-summary:' + selectionKey } }, `历史轮次 · ${olderSorted.length}`),
      ...olderSorted.map((m) => h('button.btn.sm', { type: 'button', key: 'round:' + teamNodeKey(p.run, m.id), dataset: { key: 'round:' + teamNodeKey(p.run, m.id) }, onclick: () => p.openMember(m.id) }, `第 ${m.task.round} 轮 · ${nameOf(m)} · ${stateOf(m).text}`))));
    detail._memberDetail = true;
    detail._summarySig = JSON.stringify([selectionKey, titleText, st.tone, st.text, ownerText, modelText, executionID, raceID, kpiParts, member?.error || '', ask, recentAction, hasHierarchyNote, olderSummary]);
  } else if (memberError) detail.append(memberError);
  else detail.append(h('p.team-empty', member?.loading || p.loading ? '正在读取选中成员…' : '选中成员已不在当前团队中'));
  const workspace = h('div.team-workspace', toolbar, h('div.team-columns', list, detail));
  workspace._selection = JSON.stringify([p.detailScope, p.run, p.selected]);
  body.append(workspace);
}

// Keep the actual scrolling region across a synchronous content commit. A
// content/report block anchors reading when content above it changes;
// otherwise retain the offset. Native scrollTop clamps shortened content.
export function teamReadingPosition(target) {
  const top = target.scrollTop;
  const bottom = top > 0 && target.clientHeight > 0 && target.scrollHeight - target.clientHeight - top <= 1;
  const box = target.getBoundingClientRect();
  let anchor = null, anchorTop = null;
  if (top > 0) for (const node of target.querySelectorAll('[data-key="member-content"], .task-card, .dr-result')) {
    const rect = node.getBoundingClientRect();
    if (rect.bottom > box.top && rect.top < box.bottom && (!anchor || anchor.contains(node))) {
      anchor = node;
      anchorTop = rect.top;
    }
  }
  const selector = anchor && (anchor.dataset.key ? '[data-key="member-content"]'
    : anchor.matches('.task-card') ? '.task-card' : '.dr-result');
  return { top, bottom, selector, offset: anchor ? anchorTop - box.top : null };
}

export function restoreTeamReading(target, position) {
  const next = position.selector && target.querySelector(position.selector);
  target.scrollTop = position.bottom ? target.scrollHeight
    : next ? target.scrollTop + next.getBoundingClientRect().top - target.getBoundingClientRect().top - position.offset : position.top;
}

function selectionScroll(target) {
  const position = teamReadingPosition(target);
  return () => restoreTeamReading(target, position);
}

// Keep the search input (including native IME state), keyed task rows and the
// two independent scroll positions. Dynamic detail cards use patchChildren in
// agents.js, retaining the original reply lifetime and focus rules.
export function reconcileTeamWorkspace(previous, next) {
  const target = previous.querySelector('.team-selection');
  const fresh = next.querySelector('.team-selection');
  const sameSelection = previous._selection === next._selection;
  const memberDetail = !!fresh._memberDetail;
  const sameDetailSummary = sameSelection && memberDetail && !!target._summarySig && target._summarySig === fresh._summarySig;
  target._summarySig = fresh._summarySig;
  const captureScroll = () => (sameSelection ? selectionScroll(target) : () => { target.scrollTop = 0; });
  // Member content owns its nested disclosures in AgentSessionPane. These
  // sibling disclosures belong to the same scoped execution, even while its
  // first full response is pending. Keep both native open and closed choices.
  if (sameSelection && !sameDetailSummary) {
    const disclosures = new Map([...target.children].filter(el => el.matches('details') && el.dataset.key)
      .map(el => [el.dataset.key, el.open]));
    for (const el of fresh.children) if (disclosures.has(el.dataset.key)) el.open = disclosures.get(el.dataset.key);
  }
  for (const selector of ['.team-toolbar', '.team-outline']) {
    const old = previous.querySelector(selector), fresh = next.querySelector(selector);
    if (selector === '.team-outline') {
      // morph owns children; the layout switch also changes this container's
      // class/role while retaining its independent vertical/horizontal scroll.
      for (const attr of ['class', 'role', 'aria-label', 'data-layout']) {
        const value = fresh.getAttribute(attr);
        if (value === null) old.removeAttribute(attr); else old.setAttribute(attr, value);
      }
    }
    morph(old, [...fresh.childNodes], selector === '.team-toolbar' ? { hold: 'none' } : undefined);
  }
  previous._selection = next._selection;
  return { target, next: fresh, sameSelection, memberDetail, sameDetailSummary, captureScroll };
}
