import { h, bus, icon } from './util.js';
import { createImeGuard, bindImeGuard } from './ime.js';
import { app } from './state.js';
import { apiFor } from './api.js';
import { CAP, hasCap } from './caps.js';
import { rightPanel, setRightPanel } from './file-explorer.js';
import { allPanes, focusedPane, openTerminal } from './terminals.js';
import { bgTasks, bgTasksMore } from './bgtasks.js';
import { delegateCoverage, sessionDelegates, scopedTaskRows, taskRoundRows, isOngoing } from './agent-chat-delegation-model.js';

const PAGE = 40;
function elapsed(row, now) {
  const start = Date.parse(row.started);
  const end = Date.parse(row.ended) > 0 ? Date.parse(row.ended) : isOngoing(row) ? now : 0;
  if (!(start > 0 && end >= start)) return '';
  const sec = Math.floor((end - start) / 1000);
  return sec < 60 ? `${sec} 秒` : sec < 3600 ? `${Math.floor(sec / 60)} 分 ${sec % 60} 秒` : `${Math.floor(sec / 3600)} 小时 ${Math.floor(sec / 60) % 60} 分`;
}

// Visible sessions already receive live updates. Read older task metadata
// only on demand, without polling or fetching individual worker transcripts.
export function initDelegatesPanel(panel) {
  let scope, card, tasks, coverage, filter, timer, delay, request, previous;
  let clocks = [];
  const fresh = (family = '') => ({ family, rows: [], limit: PAGE });
  let page = fresh();
  const running = h('button', { type: 'button', onclick: () => choose('running') }, '进行中');
  const all = h('button', { type: 'button', onclick: () => choose('all') }, '全部');
  const tabs = h('div.delegates-filters', { role: 'group', 'aria-label': '筛选子代理' }, running, all);
  const back = h('button.delegates-back', { type: 'button', onclick: goBack, 'aria-label': '返回全部任务', title: '返回全部任务' }, icon('chevron'), h('span'));
  const list = h('div.delegates-list', { role: 'list', 'aria-label': '当前会话的子代理和任务', tabindex: '0' });
  const more = h('button.delegates-more', { type: 'button', onclick: () => {
    if (page.error || page.next && !page.localMore) return load(page.next);
    page.limit += PAGE;
    paint();
    (more.isConnected ? more : list).focus({ preventScroll: true });
  } });
  const searchIme = createImeGuard();
  const search = h('input.text.delegates-search', {
    type: 'search', placeholder: '搜索任务、模型或阶段',
    'aria-label': '筛选子代理和任务',
    oninput: e => resetSearch(Boolean(e?.isComposing || searchIme.composing)),
    onkeydown: (e) => {
      if (searchIme.ownsKeyDown(e)) {
        if (e.key === 'Escape') e.stopPropagation?.();
        return;
      }
      if (e.key === 'Escape' && search.value) {
        e.preventDefault?.();
        e.stopPropagation?.();
        search.value = '';
        resetSearch(false);
      }
    },
  });
  bindImeGuard(search, searchIme);
  search.addEventListener('compositionend', () => resetSearch(false));
  const note = h('div.delegates-coverage', { role: 'status' });
  panel.append(tabs, back, search, list, note);

  function cancel() {
    clearTimeout(delay);
    delay = null;
    request?.abort();
    request = null;
  }
  function resetSearch(composing) {
    cancel();
    page = fresh();
    list.scrollTop = 0;
    paint();
    if (!composing && wantsHistory()) delay = setTimeout(() => load(), search.value.trim() ? 220 : 0);
  }
  function choose(next) {
    if (filter === next && !search.value && !page.error) return;
    filter = next;
    search.value = '';
    searchIme.reset();
    resetSearch(false);
  }
  function wantsHistory() {
    return card?.run && (filter === 'all' || bgTasksMore(app.wsId) > 0);
  }
  async function load(before = '') {
    cancel();
    const current = request = new AbortController();
    const { run } = card;
    const { family } = page;
    const q = family ? '' : search.value.trim();
    const state = filter === 'running' ? 'active' : '';
    page.error = '';
    paint();
    try {
      const owner = hasCap(CAP.taskHistory) ? { teamRun: run } : { run };
      const data = await apiFor(app.hostId).taskHistory(app.wsId, { ...owner, family, state, q, before }, current.signal);
      if (current !== request) return;
      if (!Array.isArray(data?.rows)) {
        page.note = '当前服务仅提供近期任务';
        return;
      }
      const items = scopedTaskRows(data, run);
      page.rows = before ? page.rows.concat(items) : items;
      page.next = data.next;
      page.note = data.scopeIncomplete ? '部分任务暂时无法读取' : '';
      if (before) page.limit += PAGE;
    } catch (e) {
      if (current !== request) return;
      if (before && e.code === 'task_history_changed') {
        page = fresh(family);
        list.scrollTop = 0;
        return load();
      }
      page.error = e.message || '读取任务历史失败';
    } finally {
      if (current === request) {
        request = null;
        page.loaded = true;
        paint();
      }
    }
  }
  function showRounds(row) {
    cancel();
    previous = { page, top: list.scrollTop, id: row.id };
    page = fresh(row.family);
    back.lastChild.textContent = row.title;
    list.scrollTop = 0;
    load();
    back.focus({ preventScroll: true });
  }
  function goBack() {
    cancel();
    page = previous.page;
    paint();
    list.scrollTop = previous.top;
    const target = Array.from(list.querySelectorAll('.delegates-rounds')).find(el => el.dataset.id === previous.id);
    (target || list).focus({ preventScroll: true });
    previous = null;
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
    const rounds = !!page.family;
    const query = !rounds && search.value.trim().toLocaleLowerCase();
    const rows = rounds ? taskRoundRows(page.rows, tasks) : sessionDelegates(card, tasks, page.rows, !!query);
    const live = rows.filter(isOngoing);
    const pool = filter === 'running' ? live : rows;
    const hits = query && new Set(page.rows.map(t => 'task:' + t.id));
    const visible = !query ? pool : pool.filter(row => hits.has(row.id) || [row.title, row.model, row.id, row.workflow, row.phase]
      .some(value => value?.toLocaleLowerCase().includes(query)));
    const models = new Set(pool.map(row => row.model).filter(Boolean));
    const savedFocus = list.contains(document.activeElement) && document.activeElement;
    const now = Date.now();
    const items = [];
    list.setAttribute('aria-busy', String(!!request));
    tabs.hidden = rounds || !rows.length && !card?.run;
    back.hidden = !rounds;
    search.hidden = rounds || !(pool.length > PAGE || page.next || search.value);
    running.textContent = `进行中 ${live.length}`;
    all.textContent = filter === 'all' && page.loaded && !page.next && !page.error && !query ? `全部 ${rows.length}` : '全部';
    running.setAttribute('aria-pressed', String(filter === 'running'));
    all.setAttribute('aria-pressed', String(filter === 'all'));
    note.textContent = page.error || page.note || (!rounds && filter === 'all' && coverage) || '';
    note.hidden = !note.textContent;
    let lastGroup, ended = false;
    for (const row of visible.slice(0, page.limit)) {
      if (!rounds && !ended && !isOngoing(row)) {
        ended = true;
        lastGroup = null;
        items.push(h('div.delegates-section', { role: 'presentation' }, '历史任务'));
      }
      const clock = h('time', elapsed(row, now));
      if (isOngoing(row) && Date.parse(row.started) > 0 && !(Date.parse(row.ended) > 0)) clocks.push([clock, row]);
      const path = [row.workflow, row.phase].filter(Boolean).join(' › ');
      if (path && lastGroup !== path) items.push(h('div.delegates-path', { role: 'presentation' }, path));
      lastGroup = path;
      const title = h('div.delegates-name', { title: [row.title, row.model].filter(Boolean).join(' · ') }, row.title);
      const state = !rounds && (row.tone === 'active' || row.tone === 'done') ? '' : row.state;
      const history = row.rounds && h('button.delegates-rounds', {
        type: 'button', dataset: { id: row.id }, 'aria-label': `查看「${row.title}」的 ${row.rounds} 轮执行`,
        onclick: () => showRounds(row),
      }, query ? `第 ${row.round} / ${row.rounds} 轮` : `${row.rounds} 轮`, icon('chevron'));
      const sub = h('div.delegates-info', state ? h('span.delegates-state', state) : null,
        row.model && (models.size > 1 || !/^(codex|claude|agy)$/i.test(row.model)) ? h('span.delegates-model', { title: row.model }, row.model) : null,
        clock.textContent ? history : null);
      items.push(h('div.delegates-item', { role: 'listitem', dataset: { tone: row.tone } },
        h('div.delegates-title', title, !state ? h('span.sr-only', row.state) : null, clock.textContent ? clock : history),
        row.preview && row.preview !== row.title ? h('div.delegates-preview', { title: row.preview }, row.preview) : null,
        sub.childElementCount ? sub : null));
    }
    page.localMore = page.limit < visible.length;
    if (!items.length && !page.error) items.push(h('div.delegates-empty', request ? '正在读取…' : query ? '没有匹配的任务'
      : rows.length ? '当前没有进行中的任务' : '当前会话没有子代理或任务'));
    if (page.localMore || page.error || page.next) {
      more.disabled = !!request && !page.localMore;
      more.textContent = page.error ? '重试' : page.localMore ? `再显示 ${Math.min(PAGE, visible.length - page.limit)} 项`
        : request ? '正在读取…' : '加载更早的记录';
      items.push(more);
    }
    list.replaceChildren(...items);
    if (savedFocus) {
      const next = savedFocus === more ? more : [...list.querySelectorAll('.delegates-rounds')].find(el => el.dataset.id === savedFocus.dataset.id);
      (next?.isConnected ? next : list).focus({ preventScroll: true });
    }
    if (clocks.length) timer = setInterval(tick, 1000);
  }

  function refresh() {
    if (document.hidden || rightPanel() !== 'delegates' || !app.wsId) {
      if (!scope) return;
      cancel();
      clearInterval(timer);
      clocks = [];
      tasks = null;
      if (document.hidden && rightPanel() === 'delegates' && app.wsId) return;
      scope = card = previous = null;
      page = fresh();
      searchIme.reset();
      list.replaceChildren();
      return;
    }
    const pane = focusedPane();
    const run = pane?.agent?.run;
    const source = run ? app.agents.get(run) || pane.agent : pane?.info?.unmanaged;
    const nextCard = pane?.ws === app.wsId && pane.hostID === app.hostId && (!source?.ws || source.ws === app.wsId) ? source : null;
    const key = JSON.stringify([app.hostId, app.wsId, run, pane?.id, nextCard?.run, hasCap(CAP.taskHistory)]);
    const next = bgTasks(app.wsId);
    const hint = delegateCoverage(nextCard?.memberRetention);
    if (scope === key && card?.members === nextCard?.members && next === tasks && coverage === hint) return;
    if (scope !== key) {
      cancel();
      scope = key;
      list.scrollTop = 0;
      previous = null;
      page = fresh();
      filter = null;
      search.value = '';
      searchIme.reset();
    }
    coverage = hint;
    card = nextCard;
    tasks = next;
    filter ||= sessionDelegates(card, tasks).some(isOngoing) ? 'running' : 'all';
    if (wantsHistory() && !page.loaded && !request && !delay) load();
    else paint();
  }
  bus.on('bgtasks', () => {
    for (const pane of allPanes()) {
      if (pane.hostID === app.hostId && pane.ws === app.wsId) pane.updateMembersEntry?.();
    }
  });
  bus.on('show-delegates', async ({ hostID, ws, ctx, terminal, intent } = {}) => {
    const targetHost = hostID || app.hostId;
    const isSameFocused = () => {
      const fp = focusedPane();
      return !!fp && fp.id === terminal && (!targetHost || fp.hostID === targetHost) && (!ws || fp.ws === ws);
    };
    if ((targetHost && targetHost !== app.hostId) || (ws && ws !== app.wsId)) {
      if (!ws) return;
      bus.emit('open-in-workspace', {
        hostID: targetHost, ws, ctx: ctx || null,
        then: async () => {
          if (targetHost !== app.hostId || ws !== app.wsId) return;
          if (terminal && !isSameFocused()) {
            if (!await openTerminal(terminal, { hostID: targetHost, ws })) return;
          }
          setRightPanel('delegates');
        },
      });
      return;
    }
    if (terminal && !isSameFocused()) {
      if (!await openTerminal(terminal, { hostID: targetHost, ws, ...(intent ? { intent } : {}) }) || (intent && !intent())) return;
    }
    setRightPanel('delegates');
  });
  for (const event of ['right-panel', 'workspace', 'host', 'caps', 'context', 'terminal-focus', 'terminals-changed', 'agents', 'agents-changed', 'bgtasks', 'settings-external']) {
    bus.on(event, refresh);
  }
  document.addEventListener('visibilitychange', refresh);
  refresh();
}
