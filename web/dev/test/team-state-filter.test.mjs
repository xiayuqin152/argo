// Production AgentSessionPane + team renderer + h/morph, with inert DOM and
// in-memory host adapters. No browser, server, real task or user-state writes.
import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, settle } from '../team-workspace-fixture.mjs';

const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);
const ids = (p) => p.body.querySelectorAll('.team-task').map((el) => el.dataset.key.slice(7)).slice(1);
const count = (p) => byKey(p, 'team-match-count').textContent;
const choose = (f, p, value) => {
  const select = byKey(p, 'team-state-filter');
  select.value = value; f.dispatch(select, 'change');
};
const search = (f, p, text) => {
  const input = byKey(p, 'team-search');
  input.value = text; f.dispatch(input, 'input');
};
function members() {
  const task = (id, state, outcome = 'running', extra = {}) => ({
    id: 'task:' + id, name: `API ${id}`, parentId: 'root', status: 'active', cli: 'Codex',
    task: { id, taskID: id, latest: id, round: 1, rounds: 1, state, outcome, cli: 'Codex' }, ...extra,
  });
  const wait = task('wait', 'running', 'blocked');
  wait.task.question = { question: { text: '需要确认验收范围' } };
  const blocked = task('blocked', 'done', 'blocked');
  blocked.task.blockers = ['需要 Lead 决定'];
  const auto = task('auto', 'done', 'blocked');
  auto.task.blockers = ['上一轮阻塞']; auto.task.autoPending = true;
  const old = task('old', 'failed', 'failed');
  old.task = { ...old.task, taskID: 'running', latest: 'running', round: 1, rounds: 2 };
  return [
    task('parent', 'done', 'reported_done', { name: '发布前检查' }),
    task('failed', 'failed', 'failed', { name: 'API 超时修复', parentId: 'task:parent' }),
    task('crashed', 'crashed', 'failed', { name: 'API 崩溃排查', parentId: 'task:parent' }),
    task('running', 'running', 'protocol_error'), task('starting', 'starting'),
    task('queue', 'queued'), wait, blocked, auto,
    task('protocol-ended', 'done', 'protocol_error'), task('done', 'done', 'reported_done'),
    task('unknown', 'unknown', 'protocol_error', { status: 'unknown' }),
    task('cancelled', 'cancelled', 'cancelled'), old,
    { id: 'native-error', name: 'API 原生成员', parentId: 'task:parent', status: 'error', cli: 'Kimi' },
    { id: 'native-active', name: 'API 原生运行', parentId: 'root', status: 'active' },
    { id: 'native-queued', name: 'API 原生排队', parentId: 'root', status: 'pending' },
    { id: 'native-wait', name: 'API 原生等待', parentId: 'root', status: 'waiting' },
    { id: 'native-unknown', name: 'API 原生 unknown', parentId: 'root', status: 'unknown' },
  ];
}
async function fixture(t) {
  const f = await teamFixture({ members: members() }), p = f.createPane();
  t.after(() => p.dispose()); await settle(); await settle();
  return { f, p };
}

test('state select uses real lifecycles, latest families and ended failure outcomes', async (t) => {
  const { f, p } = await fixture(t), calls = f.calls.length;
  const select = byKey(p, 'team-state-filter');
  assert.equal(select.tagName, 'select');
  assert.equal(select.getAttribute('aria-label'), '筛选团队任务状态');
  assert.deepEqual(select.querySelectorAll('option').map((o) => [o.getAttribute('value'), o.textContent]),
    [['all', '全部状态'], ['attention', '需关注'], ['unopened', '待看结果'], ['active', '进行中'], ['waiting', '待回复'], ['blocked', '受阻'], ['failed', '失败'], ['queued', '排队中']]);
  assert.equal(select.querySelectorAll('option').find((o) => o.getAttribute('selected') !== null).getAttribute('value'), 'all');
  assert.equal(byKey(p, 'member:task:failed'), null, 'all keeps the accepted folded-history default');
  assert.equal(byKey(p, 'team-match-count'), null);
  assert.deepEqual(ids(p).sort(), ['task:running', 'task:starting', 'task:queue', 'task:wait', 'task:blocked',
    'native-active', 'native-queued', 'native-wait'].sort(), 'all preserves every current lifecycle');
  for (const [filter, expected] of [
    ['active', ['task:running', 'task:starting', 'native-active']],
    ['queued', ['task:queue', 'native-queued']],
    ['waiting', ['task:wait', 'task:blocked', 'native-wait']],
    ['failed', ['task:parent', 'task:failed', 'task:crashed', 'native-error', 'task:protocol-ended']],
  ]) {
    choose(f, p, filter);
    if (filter === 'active') {
      const current = byKey(p, 'team-state-filter');
      assert.equal(current.title, '进行中包含运行中和启动中，不含排队中或待回复');
      assert.equal(current.getAttribute('aria-description'), current.title);
    }
    assert.deepEqual(ids(p).sort(), expected.sort(), filter);
    assert.equal(count(p), `匹配 ${expected.length - (filter === 'failed' ? 1 : 0)} 个任务`);
  }
  assert.equal(byKey(p, 'member:task:old'), null, 'an older failed round does not match its running family');
  assert.equal(byKey(p, 'member:task:unknown'), null, 'unknown process with a protocol error is not guessed as failed');
  assert.equal(byKey(p, 'member:task:running'), null, 'running protocol error is active, not an ended failure');
  choose(f, p, 'all'); search(f, p, 'unknown');
  assert.deepEqual(ids(p).sort(), ['task:unknown', 'native-unknown'].sort());
  for (const id of ids(p)) assert.equal(byKey(p, 'member:' + id).querySelector('.team-task-state').textContent, '状态未知');
  assert.equal(f.card.members.find((m) => m.id === 'task:unknown').task.state, 'unknown');
  assert.equal(f.calls.length, calls, 'switching filters never loads full team/member records');
});

test('search intersects state, keeps ancestors as context and restores original folds', async (t) => {
  const { f, p } = await fixture(t);
  p.teamHistoryOpen = true; p.renderSummary();
  f.dispatch(byKey(p, 'member:task:parent').querySelector('button'), 'click');
  assert.equal(byKey(p, 'member:task:failed'), null);
  choose(f, p, 'failed');
  const parent = byKey(p, 'member:task:parent');
  assert.equal(parent.getAttribute('aria-expanded'), 'true', 'filter reveals the true path through a previously folded parent');
  assert.match(parent.getAttribute('aria-label'), /父级路径，不计入匹配/);
  assert.equal(parent.querySelector('.team-task-path').textContent, '父级路径');
  search(f, p, 'API'); assert.equal(count(p), '匹配 4 个任务');
  search(f, p, '超时');
  assert.deepEqual(ids(p), ['task:parent', 'task:failed']);
  assert.equal(byKey(p, 'member:task:failed').getAttribute('aria-level'), '3');
  assert.equal(count(p), '匹配 1 个任务', 'context parent is excluded from the member count');
  search(f, p, 'Kimi');
  assert.deepEqual(ids(p), ['task:parent', 'native-error'], 'state filter also combines with owner search');
  search(f, p, 'does-not-exist');
  assert.equal(count(p), '匹配 0 个任务');
  assert.match(byKey(p, 'team-outline').textContent, /没有匹配任务.*恢复全部/);
  const selected = p.selected;
  f.dispatch(byKey(p, 'team-filter-reset'), 'click');
  assert.equal(p.teamQuery, ''); assert.equal(p.teamStateFilter, 'all');
  assert.equal(byKey(p, 'team-search').value, '');
  assert.equal(byKey(p, 'team-state-filter').value, 'all');
  assert.equal(p.selected, selected);
  assert.equal(f.context.document.activeElement, byKey(p, 'team-search'));
  assert.equal(byKey(p, 'member:task:failed'), null, 'clearing filters restores the user’s original fold');
  assert.equal(byKey(p, 'member:task:parent').getAttribute('aria-expanded'), 'false');
});

test('filter changes and live member transitions retain selected detail, focus and scroll', async (t) => {
  const { f, p } = await fixture(t);
  p.openMember('task:running'); await settle();
  const selected = p.selected, data = p.member.data, content = byKey(p, 'member-content');
  const detail = byKey(p, 'team-selection'), select = byKey(p, 'team-state-filter');
  detail.scrollTop = 117; select.focus();
  const calls = f.calls.length;
  choose(f, p, 'failed');
  assert.equal(byKey(p, 'member:task:running'), null);
  assert.equal(p.selected, selected); assert.equal(p.member.data, data);
  assert.equal(byKey(p, 'member-content'), content); assert.equal(detail.scrollTop, 117);
  assert.equal(byKey(p, 'team-state-filter'), select); assert.equal(f.context.document.activeElement, select);
  choose(f, p, 'active');
  f.card.members = f.card.members.map((m) => m.id === selected
    ? { ...m, status: 'error', ended: '2026-11-14T01:00:00Z', task: { ...m.task, state: 'failed', outcome: 'failed' } } : m);
  p.onAgents(new Set(['lead']));
  assert.equal(byKey(p, 'member:task:running'), null, 'live transition removes only the filtered outline row');
  assert.equal(count(p), '匹配 2 个任务');
  assert.equal(p.selected, selected); assert.equal(p.member.data, data);
  assert.equal(byKey(p, 'member-content'), content); assert.equal(detail.scrollTop, 117);
  assert.equal(f.context.document.activeElement, select);
  assert.equal(byKey(p, 'team-selection').querySelector('.team-task-state').textContent, '失败');
  choose(f, p, 'failed'); assert.ok(byKey(p, 'member:task:running'));
  assert.equal(count(p), '匹配 5 个任务');
  search(f, p, 'no match');
  assert.equal(p.selected, selected); assert.equal(byKey(p, 'member-content'), content);
  assert.equal(f.calls.length, calls, 'filter/search and immediate feed rendering add no detail fetches');
});

test('native filter controls leave keys to the browser and filtered tree navigation uses visible order', async (t) => {
  const { f, p } = await fixture(t), selected = p.selected;
  const select = byKey(p, 'team-state-filter');
  assert.notEqual(select.getAttribute('tabindex'), '-1');
  assert.equal(select._on.keydown, undefined, 'native select keyboard handling is not intercepted');
  select.focus(); choose(f, p, 'failed');
  assert.equal(p.selected, selected, 'keyboard-originated change does not select another member');
  assert.equal(f.context.document.activeElement, select);
  const lead = byKey(p, 'team-lead');
  assert.equal(lead.getAttribute('tabindex'), '0', 'a filtered-out selection retains a tree keyboard entrance');
  f.dispatch(lead, 'keydown', { key: 'ArrowDown' }); await settle();
  assert.equal(p.selected, 'task:parent', 'context row stays at its true place in keyboard order');
  f.dispatch(byKey(p, 'member:task:parent'), 'keydown', { key: 'ArrowDown' }); await settle();
  assert.equal(p.selected, 'task:failed');
  assert.equal(f.context.document.activeElement, byKey(p, 'member:task:failed'));
  assert.equal(byKey(p, 'member:task:failed').scrolledIntoView, true);
  f.dispatch(byKey(p, 'member:task:failed'), 'keydown', { key: 'End' }); await settle();
  assert.equal(p.selected, ids(p).at(-1));
  f.dispatch(byKey(p, 'member:' + p.selected), 'keydown', { key: 'Enter' }); await settle();
  assert.equal(p.member.data.id, p.selected);
  search(f, p, 'empty result');
  const reset = byKey(p, 'team-filter-reset');
  assert.equal(reset.tagName, 'button'); assert.equal(reset.getAttribute('type'), 'button');
  assert.notEqual(reset.getAttribute('tabindex'), '-1'); assert.equal(reset._on.keydown, undefined);
  reset.focus(); f.dispatch(reset, 'click', { detail: 0 });
  assert.equal(p.teamStateFilter, 'all'); assert.equal(p.teamQuery, '');
  assert.equal(f.context.document.activeElement, byKey(p, 'team-search'));
});
