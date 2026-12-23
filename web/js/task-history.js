// The sidebar only shows work that is happening now. Read older reports
// on demand, for the workspace that opened this dialog.
import { apiFor } from './api.js';
import { bgTasks, openBgTask, refreshBgTasks } from './bgtasks.js';
import { baseLine, stateEnded } from './team-model.js';
import { rowState, rowTone } from './bgtasks-model.js';
import { app } from './state.js';
import { currentTerminalId, paneOf } from './terminals.js';
import { whenText } from './time-text.js';
import { modal } from './ui.js';
import { h, bus, icon, asset, ensureStylesheet } from './util.js';

const filters = [['', '全部'], ['active', '进行中'], ['attention', '待处理'], ['done', '已完成'], ['closed', '已取消或续跑']];

export function openTaskHistory() {
  const ws = app.wsId, host = app.hostId;
  const run = paneOf(currentTerminalId())?.agent?.run;
  const same = () => ws === app.wsId && host === app.hostId;
  const api = apiFor(host);
  ensureStylesheet('task-history-css', asset('/css/task-history.css'));
  const search = h('input', { type: 'search', placeholder: '搜索任务、分组、CLI、模型或汇报', 'aria-label': '搜索后台任务' });
  const status = h('div.history-info', { role: 'status' });
  const list = h('div.history-rows');
  const more = h('button.history-more', { type: 'button', hidden: true, onclick: () => load(more.dataset.cursor) }, '查看更多');
  const only = h('input', { type: 'checkbox', onchange: reset });
  const filter = h('div.history-states', { role: 'group', 'aria-label': '任务状态' },
    filters.map(([key, label]) => h('button', { type: 'button', 'aria-pressed': String(!key), dataset: { key }, onclick: () => {
      state = key;
      for (const b of filter.children) b.setAttribute('aria-pressed', String(b.dataset.key === state));
      reset();
    } }, label)));
  const controls = h('div.history-controls', { dataset: { draft: 'off' } },
    h('div.history-search', icon('search'), search),
    h('div.history-filter', filter, run && h('label', only, '当前会话')));
  const back = h('button.history-back', { type: 'button', hidden: true, onclick: () => {
    family = '';
    controls.hidden = false;
    back.hidden = true;
    paged = saved.paged;
    list.replaceChildren(...saved.rows);
    syncRows();
    status.textContent = saved.status;
    more.dataset.cursor = saved.cursor;
    more.hidden = !saved.cursor;
    request?.abort();
    results.scrollTop = saved.y;
    saved.focus.focus({ preventScroll: true });
    saved = null;
  } }, icon('back'), '返回任务');
  const results = h('div.history-results', list, more);
  const changes = h('span', { hidden: true }, '有更新');
  const refresh = h('button.history-refresh', { type: 'button', title: '刷新任务', 'aria-label': '刷新任务', onclick: () => { refreshBgTasks(); reset(); } }, changes, icon('refresh'));
  const body = h('div.task-history', controls, back, h('div.history-meta', status, refresh), results);
  let state = '', family = '', request, timer, ctl, saved;
  const byExecution = tasks => new Map(tasks.map(t => [t.id, t]));
  let feed = bgTasks(ws);
  let live = byExecution(feed);
  let paged = false;
  function reset() {
    clearTimeout(timer);
    load();
  }
  // History is paged and carries the exact round. Merge the live feed by
  // execution ID, without replacing a focused button or a search snippet.
  function syncRows() {
    for (const entry of list.children) {
      const t = live.get(entry.dataset.execution);
      const branch = entry.querySelector('.history-branch');
      const label = baseLine(t?.worktree, { compact: true });
      if (branch.textContent !== label) branch.textContent = label;
      branch.title = baseLine(t?.worktree);
      branch.hidden = !label;
      if (!t || entry.dataset.ended && !stateEnded(t.state)) continue;
      const stateText = entry.querySelector('.history-state');
      const next = rowState(t);
      const transitioned = stateText.textContent !== next;
      if (transitioned) stateText.textContent = next;
      const tone = rowTone(t);
      if (entry.dataset.tone !== tone) entry.dataset.tone = tone;
      if (!entry.dataset.ended && stateEnded(t.state)) entry.dataset.ended = '1';
      if (search.value.trim() && !family) continue;
      const text = t.ask || t.summary || t.errorSummary || t.error || t.queueMessage || '';
      // History can already have a full report while the feed has no summary.
      if (!text && !transitioned) continue;
      const summary = entry.querySelector('.history-summary');
      if (summary.textContent !== text) summary.textContent = text;
      summary.hidden = !text;
    }
  }
  function onTasks() {
    const tasks = bgTasks(ws);
    if (!same() || feed === tasks) return;
    const prev = live;
    feed = tasks;
    live = byExecution(tasks);
    syncRows();
    const changed = tasks.some(t => (!only.checked || t.run === run) &&
      (!prev.has(t.id) || rowState(prev.get(t.id)) !== rowState(t)));
    if (!changed) return;
    // A different set of results may now match. Keep a reader's place in
    // earlier pages and rounds; update the first page when it is at rest.
    if (request || family || paged || results.scrollTop || results.contains(document.activeElement) || search.value) {
      changes.hidden = false;
    } else load('', true);
  }
  function row(t) {
    const title = t.name || t.id;
    const launch = () => {
      if (!same()) return;
      ctl.close(true, { restoreFocus: false });
      openBgTask(t.id);
    };
    const roundLabel = (family || search.value.trim()) && t.rounds > 1 ? `第 ${t.round} 轮` : '';
    const rounds = !family && t.rounds > 1 && h('button.history-rounds', { type: 'button', title: `查看「${title}」的全部执行`, onclick: (e) => {
      saved = { paged, rows: [...list.children], y: results.scrollTop, cursor: more.dataset.cursor, status: status.textContent, focus: e.currentTarget };
      family = t.taskID;
      back.hidden = false;
      controls.hidden = true;
      back.focus();
      reset();
    } }, `${t.rounds} 轮`, icon('chevron'));
    return h('div.history-entry', { dataset: { tone: rowTone(t), execution: t.id, ended: stateEnded(t.state) ? '1' : '' } },
      h('button.history-open', { type: 'button', title: `打开执行过程 · ${t.id}`, onclick: launch },
        h('div.history-line', h('strong', title), h('time', { dateTime: t.created }, whenText(t.created))),
        h('span.history-summary', { hidden: !t.summary }, t.summary),
        h('div.history-line.history-details', h('span.history-state', rowState(t)), h('span', [t.team, t.cli, t.model, roundLabel].filter(Boolean).join('  ·  ')),
          h('span.history-branch', { hidden: true }))),
      rounds);
  }
  async function load(before = '', background = false) {
    request?.abort();
    const { signal } = request = new AbortController();
    if (!background) {
      if (!before) {
        list.replaceChildren();
        results.scrollTop = 0;
        more.dataset.cursor = '';
        changes.hidden = true;
      }
      more.hidden = true;
      status.textContent = '正在读取任务…';
    }
    const query = family ? { family } : { q: search.value.trim(), state, run: only.checked ? run : '' };
    try {
      const data = await api.taskHistory(ws, { ...query, before }, signal);
      if (signal.aborted || !same()) return;
      if (!Array.isArray(data?.rows)) throw new Error('这台主机需要更新 Argo 服务才能查看历史');
      if (background && (results.scrollTop || results.contains(document.activeElement))) { changes.hidden = false; return; }
      const count = data.total ? `${data.total} ${family || query.q ? '次执行' : '个任务'}` : '没有匹配的任务';
      const workspace = app.ws.name === 'default' ? app.projects.find(p => p.id === app.ws.projectId)?.name || app.ws.name : app.ws.name;
      const scope = family ? '全部轮次' : query.run ? '当前会话' : workspace;
      const label = family || !data.total ? '' : filters.find(([key]) => key === state)[1] + ' ';
      status.textContent = [scope, label + count, data.unreadable && `${data.unreadable} 条记录无法读取`].filter(Boolean).join('  /  ');
      if (background) list.replaceChildren();
      paged = !!before;
      const first = list.childElementCount;
      list.append(...data.rows.map(row));
      syncRows();
      more.dataset.cursor = data.next || '';
      more.hidden = !data.next;
      if (before) list.children[first]?.querySelector('button')?.focus();
    } catch (e) {
      if (signal.aborted || !same()) return;
      status.textContent = e.message;
      if (!background) more.hidden = !before;
      if (before) more.focus({ preventScroll: true });
    } finally {
      if (request?.signal === signal) request = null;
    }
  }
  search.addEventListener('compositionend', () => { clearTimeout(timer); timer = setTimeout(reset, 200); });
  search.addEventListener('input', (e) => {
    clearTimeout(timer);
    request?.abort();
    more.hidden = true;
    list.replaceChildren();
    if (!e.isComposing) timer = setTimeout(reset, 200);
  });
  const changed = () => { if (!same()) ctl.close(); };
  const off = [bus.on('workspace', changed), bus.on('host', changed), bus.on('bgtasks', onTasks)];
  return modal({ title: '后台任务', center: true, body,
    init(dialog) { ctl = dialog; dialog.box.classList.add('task-history-dialog'); reset(); },
    onDispose() { clearTimeout(timer); request?.abort(); off.forEach((fn) => fn()); },
  });
}
