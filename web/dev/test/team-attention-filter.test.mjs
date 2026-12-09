// Real pane/renderer/h/morph; only inert DOM and host adapters are substituted.
import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, settle, deferred, memberDetail } from '../team-workspace-fixture.mjs';

const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);
const ids = (p) => p.body.querySelectorAll('.team-task').map((r) => r.dataset.key.slice(7)).slice(1);
const count = (p) => byKey(p, 'team-match-count').textContent;
const choose = (f, p, value = 'attention') => {
  const select = byKey(p, 'team-state-filter');
  select.value = value; f.dispatch(select, 'change');
};
const search = (f, p, value) => {
  const input = byKey(p, 'team-search'); input.value = value; f.dispatch(input, 'input');
};
function members() {
  const task = (id, state, outcome = 'running', extra = {}) => ({
    id: 'task:' + id, name: 'API ' + id, parentId: 'root', status: 'active', cli: 'Codex',
    task: { id, taskID: id, latest: id, state, outcome, round: 1, rounds: 1, cli: 'Codex', model: 'gpt-6.1-sol' }, ...extra,
  });
  const reply = task('reply', 'running', 'blocked');
  reply.task.question = { question: { text: '请确认实现范围' } };
  const blocked = task('blocked', 'done', 'blocked'); blocked.task.blockers = ['需要 Lead 决定'];
  const auto = task('auto', 'done', 'blocked'); auto.task.blockers = ['已安排自动续跑']; auto.task.autoPending = true;
  const old = task('old', 'failed', 'failed');
  old.task = { ...old.task, taskID: 'busy', latest: 'busy', rounds: 2 };
  return [
    task('parent', 'done', 'reported_done', { name: '发布前检查' }),
    task('failed', 'failed', 'failed', { parentId: 'task:parent', name: 'API 超时修复' }),
    task('crashed', 'crashed', 'failed', { parentId: 'task:parent' }),
    reply, blocked, task('bad-result', 'done', 'protocol_error'),
    task('busy', 'running'), old, task('queue', 'queued'), task('starting', 'starting'),
    task('warning', 'running', 'protocol_error'), task('done', 'done', 'reported_done'),
    task('cancelled', 'cancelled', 'cancelled'), task('unknown', 'unknown', 'protocol_error'), auto,
    { id: 'native-wait', parentId: 'root', name: '原生待回复', status: 'waiting', cli: 'Kimi' },
    { id: 'native-error', parentId: 'root', name: '原生失败', status: 'error', cli: 'Kimi' },
    { id: 'native-active', parentId: 'root', name: '原生执行中', status: 'active' },
  ];
}
async function ready(t) {
  const f = await teamFixture({ members: members() }), p = f.createPane();
  t.after(() => p.dispose()); await settle(); await settle();
  return { f, p };
}

test('one attention choice combines replies and failures of current families without changing controls or records', async (t) => {
  const { f, p } = await ready(t), original = JSON.stringify(f.card.members), calls = f.calls.length;
  const select = byKey(p, 'team-state-filter'), filters = p.body.querySelector('.team-filters');
  choose(f, p);
  assert.deepEqual(ids(p).sort(), ['task:parent', 'task:failed', 'task:crashed', 'task:reply', 'task:blocked',
    'task:bad-result', 'native-wait', 'native-error'].sort());
  assert.equal(count(p), '匹配 7 个任务', 'the real ancestor is context, not another actionable member');
  assert.equal(byKey(p, 'member:task:failed').getAttribute('aria-level'), '3');
  assert.match(byKey(p, 'member:task:parent').getAttribute('aria-label'), /父级路径，不计入匹配/);
  assert.equal(byKey(p, 'team-state-filter'), select);
  assert.equal(select.getAttribute('aria-label'), '筛选团队任务状态');
  assert.equal(select.getAttribute('aria-description'), '待回复、执行失败或待处理复核的最新任务，保留真实父级路径');
  assert.equal(select.title, select.getAttribute('aria-description'));
  assert.equal(select._on.keydown, undefined, 'the native select owns its keyboard interaction');
  assert.equal(p.body.querySelector('.team-filters'), filters);
  assert.equal(filters.querySelectorAll('input').length, 1);
  assert.equal(filters.querySelectorAll('select').length, 2, 'state filter and the existing hierarchy/model classifier');
  assert.equal(filters.querySelectorAll('button').length, 4, 'timeline/board/list view switch and the explicit report search entry');
  assert.equal(byKey(p, 'team-report-mode').textContent, '汇报与文件');
  assert.equal(JSON.stringify(f.card.members), original, 'filtering does not mutate persisted/feed records');
  assert.equal(f.calls.length, calls, 'filtering does not fetch or poll');
});

test('attention intersects task/model/owner search and a click opens the exact matching execution', async (t) => {
  const { f, p } = await ready(t);
  choose(f, p); search(f, p, 'gpt-6.1-sol');
  assert.equal(count(p), '匹配 5 个任务');
  search(f, p, 'Kimi'); assert.deepEqual(ids(p).sort(), ['native-wait', 'native-error'].sort());
  search(f, p, '超时');
  assert.deepEqual(ids(p), ['task:parent', 'task:failed']);
  assert.equal(count(p), '匹配 1 个任务');
  f.dispatch(byKey(p, 'member:task:failed'), 'click'); await settle();
  assert.equal(p.selected, 'task:failed'); assert.equal(p.member.data.id, 'task:failed');
  assert.match(byKey(p, 'team-selection').textContent, /API 超时修复/);
  assert.deepEqual(f.calls.filter((c) => c[0] === 'member').at(-1).slice(0, 4), ['member', 'fixture', 'lead', 'task:failed']);
  search(f, p, '无匹配任务');
  assert.equal(count(p), '匹配 0 个任务'); assert.equal(p.selected, 'task:failed');
  f.dispatch(byKey(p, 'team-filter-reset'), 'click');
  assert.equal(p.teamStateFilter, 'all'); assert.equal(p.teamQuery, '');
  assert.equal(byKey(p, 'team-state-filter').getAttribute('aria-description'), null);
  assert.equal(f.context.document.activeElement, byKey(p, 'team-search'));
});

test('attention keeps native focus, visible keyboard order and selected details across a resolved task update', async (t) => {
  const { f, p } = await ready(t), select = byKey(p, 'team-state-filter');
  select.focus(); choose(f, p);
  assert.equal(f.context.document.activeElement, select);
  const lead = byKey(p, 'team-lead');
  f.dispatch(lead, 'keydown', { key: 'End' }); await settle();
  const last = ids(p).at(-1);
  assert.equal(p.selected, last); assert.equal(f.context.document.activeElement, byKey(p, 'member:' + last));
  f.dispatch(byKey(p, 'member:' + last), 'keydown', { key: ' ' }); await settle();
  assert.equal(p.member.data.id, last);
  f.dispatch(byKey(p, 'member:' + last), 'keydown', { key: 'Home' }); await settle();
  assert.equal(p.selected, null); assert.equal(f.context.document.activeElement, byKey(p, 'team-lead'));
  f.dispatch(byKey(p, 'team-lead'), 'keydown', { key: 'ArrowDown' }); await settle();
  assert.equal(p.selected, ids(p)[0]);
  f.dispatch(byKey(p, 'member:' + p.selected), 'keydown', { key: 'Enter' }); await settle();
  assert.equal(p.member.data.id, p.selected);

  p.openMember('task:failed'); await settle();
  const content = byKey(p, 'member-content'), detail = byKey(p, 'team-selection');
  detail.scrollTop = 85; select.focus();
  const calls = f.calls.length;
  f.card.members = f.card.members.map((m) => m.id === 'task:failed'
    ? { ...m, status: 'complete', task: { ...m.task, state: 'done', outcome: 'reported_done' } } : m);
  p.onAgents(new Set(['lead']));
  assert.equal(byKey(p, 'member:task:failed'), null);
  assert.equal(count(p), '匹配 6 个任务');
  assert.equal(p.selected, 'task:failed'); assert.equal(byKey(p, 'member-content'), content);
  assert.equal(detail.scrollTop, 85); assert.equal(f.context.document.activeElement, select);
  assert.equal(f.calls.length, calls, 'existing feed update renders immediately without another request');
});

test('attention queries stay pane-local and a late response from another host/run cannot replace filtered member details', async (t) => {
  const { f, p } = await ready(t), wait = deferred();
  choose(f, p); search(f, p, '超时');
  f.state.member = () => wait.promise;
  f.dispatch(byKey(p, 'member:task:failed'), 'click'); await settle();
  assert.deepEqual(f.calls.filter((c) => c[0] === 'member').at(-1).slice(0, 4), ['member', 'fixture', 'lead', 'task:failed']);
  const nextMembers = members().map((m) => ({ ...m, name: 'B ' + m.name }));
  f.state.hostID = 'host-b'; f.app.wsId = 'workspace-b';
  f.app.agents.set('lead-b', { ...f.card, run: 'lead-b', title: 'B 团队', ws: 'workspace-b', members: nextMembers });
  f.state.agent = async () => ({ id: 'root', leader: true, members: nextMembers });
  f.state.member = async (id) => memberDetail(nextMembers.find((m) => m.id === id));
  const next = f.createPane({ id: 'lead-b@team', run: 'lead-b' }); t.after(() => next.dispose());
  await settle(); await settle();
  assert.equal(byKey(next, 'team-state-filter').querySelectorAll('option').find((o) => o.getAttribute('selected') !== null).getAttribute('value'), 'all', 'another pane starts with its own filter');
  assert.equal(byKey(next, 'team-search').value, '');
  choose(f, next); search(f, next, 'B API 超时');
  f.dispatch(byKey(next, 'member:task:failed'), 'click'); await settle();
  assert.deepEqual(f.calls.filter((c) => c[0] === 'member').at(-1).slice(0, 4), ['member', 'host-b', 'lead-b', 'task:failed']);
  const current = next.member.data, content = byKey(next, 'member-content');
  assert.equal(current.name, 'B API 超时修复'); assert.equal(p.teamQuery, '超时');
  wait.resolve(memberDetail(members().find((m) => m.id === 'task:failed'))); await settle();
  assert.equal(p.member.data, null, 'the old host response was discarded');
  assert.equal(next.member.data, current); assert.equal(byKey(next, 'member-content'), content);
  assert.match(byKey(next, 'team-selection').textContent, /B API 超时修复/);
  assert.equal(next.teamQuery, 'B API 超时'); assert.equal(next.teamStateFilter, 'attention');
});
