import { h, bus } from './util.js';
import { app } from './state.js';
import { rightPanel, setRightPanel } from './file-explorer.js';
import { focusedPane, openTerminal } from './terminals.js';
import { bgTasks } from './bgtasks.js';
import { delegateCoverage, sessionDelegates, isOngoing } from './agent-chat-delegation-model.js';

const PAGE = 40;
function elapsed(row, now) {
  const start = Date.parse(row.started);
  const end = Date.parse(row.ended) > 0 ? Date.parse(row.ended) : isOngoing(row) ? now : 0;
  if (!(start > 0 && end >= start)) return '';
  const sec = Math.floor((end - start) / 1000);
  return sec < 60 ? `${sec} 秒` : sec < 3600 ? `${Math.floor(sec / 60)} 分 ${sec % 60} 秒` : `${Math.floor(sec / 3600)} 小时 ${Math.floor(sec / 60) % 60} 分`;
}

// The pane is a projection of the current session. It never reads per-worker
// transcripts or owns a separate poller for the task list.
export function initDelegatesPanel(panel) {
  let scope, members, tasks, timer, filter, coverage, limit = PAGE;
  let rows = [], clocks = [];
  const running = h('button', { type: 'button', onclick: () => choose('running') }, '进行中');
  const all = h('button', { type: 'button', onclick: () => choose('all') }, '全部');
  const tabs = h('div.delegates-filters', { role: 'group', 'aria-label': '筛选子代理' }, running, all);
  const list = h('div.delegates-list', { role: 'list', 'aria-label': '当前会话的子代理和任务', tabindex: '0' });
  const more = h('button.delegates-more', { type: 'button', onclick: () => {
    limit += PAGE;
    paint();
    (more.isConnected ? more : list).focus({ preventScroll: true });
  } });
  const search = h('input.text.delegates-search', { type: 'search', placeholder: '筛选任务、模型或阶段',
    'aria-label': '筛选子代理和任务', oninput: () => { limit = PAGE; list.scrollTop = 0; paint(); } });
  const note = h('div.delegates-coverage');
  panel.append(tabs, search, list, note);

  function choose(next) {
    filter = next;
    search.value = '';
    limit = PAGE;
    list.scrollTop = 0;
    paint();
  }
  function tick() {
    const now = Date.now();
    for (const [node, row] of clocks) {
      const value = elapsed(row, now);
      if (node.textContent !== value) node.textContent = value;
    }
  }
  function paint() {
    clearInterval(timer);
    clocks = [];
    const live = rows.filter(isOngoing);
    const active = filter || (live.length ? 'running' : 'all');
    const pool = active === 'running' ? live : rows;
    search.hidden = pool.length <= PAGE && !search.value;
    const query = search.value.trim().toLocaleLowerCase();
    const visible = !query ? pool : pool.filter(row => [row.title, row.model, row.id, row.workflow, row.phase]
      .some(value => value?.toLocaleLowerCase().includes(query)));
    note.textContent = active === 'all' ? coverage : '';
    note.hidden = !note.textContent;
    running.textContent = `进行中 ${live.length}`;
    all.textContent = `全部 ${rows.length}`;
    tabs.hidden = !rows.length;
    running.setAttribute('aria-pressed', String(active === 'running'));
    all.setAttribute('aria-pressed', String(active === 'all'));
    if (!visible.length) {
      list.replaceChildren(h('div.delegates-empty', query ? '没有匹配的任务' : rows.length ? '当前没有进行中的任务' : '当前会话没有子代理或任务'));
      return;
    }
    const now = Date.now();
    const items = [];
    let lastGroup;
    for (const row of visible.slice(0, limit)) {
      const timer = h('time', elapsed(row, now));
      if (isOngoing(row) && Date.parse(row.started) > 0 && !(Date.parse(row.ended) > 0)) clocks.push([timer, row]);
      const path = [row.workflow, row.phase].filter(Boolean).join(' › ');
      if (path && lastGroup !== path) items.push(h('div.delegates-path', { role: 'presentation' }, path));
      lastGroup = path;
      items.push(h('div.delegates-item', { role: 'listitem', dataset: { tone: row.tone } },
        h('div.delegates-name', { title: row.title }, row.title),
        h('div.delegates-info', h('span.delegates-state', row.state),
          row.model ? h('span.delegates-model', { title: row.model }, row.model) : null, timer)));
    }
    if (limit < visible.length) {
      more.textContent = `再显示 ${Math.min(PAGE, visible.length - limit)} 项`;
      items.push(more);
    }
    list.replaceChildren(...items);
    if (clocks.length) timer = setInterval(tick, 1000);
  }
  function refresh() {
    if (document.hidden) {
      clearInterval(timer);
      tasks = null;
      return;
    }
    if (rightPanel() !== 'delegates' || !app.wsId) {
      if (!scope) return;
      clearInterval(timer);
      clocks = [];
      scope = members = tasks = null;
      rows = [];
      list.replaceChildren();
      return;
    }
    const pane = focusedPane();
    const run = pane?.agent?.run;
    const source = run ? app.agents.get(run) : pane?.info?.unmanaged;
    const card = pane?.ws === app.wsId && pane.hostID === app.hostId && (!source?.ws || source.ws === app.wsId) ? source : null;
    const key = JSON.stringify([app.hostId, app.wsId, run, pane?.id]);
    const next = bgTasks(app.wsId);
    const hint = delegateCoverage(card?.memberRetention);
    if (scope === key && members === card?.members && next === tasks && coverage === hint) return;
    coverage = hint;
    if (scope !== key) {
      scope = key;
      list.scrollTop = 0;
      limit = PAGE;
      filter = null;
      search.value = '';
    }
    members = card?.members;
    tasks = next;
    rows = sessionDelegates(card, tasks);
    paint();
  }
  bus.on('show-delegates', async ({ terminal, intent } = {}) => {
    if (terminal && focusedPane()?.id !== terminal) {
      if (!await openTerminal(terminal, { intent }) || !intent()) return;
    }
    setRightPanel('delegates');
  });
  for (const event of ['right-panel', 'workspace', 'host', 'context', 'terminal-focus', 'terminals-changed', 'agents', 'agents-changed', 'bgtasks', 'settings-external']) {
    bus.on(event, refresh);
  }
  document.addEventListener('visibilitychange', refresh);
  refresh();
}
