// Production pane, state projection and DOM builders; host adapters are inert.
import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, settle } from '../team-workspace-fixture.mjs';

const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);
const current = 't1117-160000-a0000001', previous = 't1117-155000-a0000000';
const rowIDs = p => p.body.querySelectorAll('.team-task, .team-worker-card')
  .map(el => el.dataset.key).filter(key => key.startsWith('member:')).map(key => key.slice(7));
const choose = (f, p, value) => {
  const select = byKey(p, 'team-state-filter'); select.value = value; f.dispatch(select, 'change');
};
const search = (f, p, value) => {
  const input = byKey(p, 'team-search'); input.value = value; f.dispatch(input, 'input');
};
function members() {
  const task = (id, state, outcome = 'running', fields = {}) => ({
    id: 'task:' + id, name: id, parentId: 'root', cli: 'Codex',
    status: state === 'done' ? 'complete' : 'active',
    ended: state === 'done' ? '2026-11-17T00:00:00Z' : '0001-01-01T00:00:00Z',
    task: { id, taskID: id, latest: id, state, outcome, round: 1, rounds: 1, cli: 'Codex', ...fields },
  });
  const blocked = task(current, 'done', 'blocked', { taskID: 'blocked-family', round: 2, rounds: 2, unacked: 2 });
  blocked.name = 'API dependency'; blocked.parentId = 'task:parent';
  const old = task(previous, 'done', 'blocked', { taskID: 'blocked-family', latest: current, rounds: 2 });
  const question = { id: 'question', question: { text: '需要 Lead 决定' } };
  return [task('parent', 'done', 'reported_done'), blocked, old,
    task('blocked-question', 'done', 'blocked', { question, unacked: 1 }),
    task('running-question', 'running', 'blocked', { question }),
    task('starting', 'starting', 'blocked'), task('queued', 'queued', 'blocked'),
    task('auto-pending', 'done', 'blocked', { autoPending: true }),
    task('auto-next', 'done', 'blocked', { autoNext: 'successor' }),
    task('partial', 'done', 'partial'), task('failed', 'failed', 'failed'),
    { id: 'native-wait', name: '原生待回复', parentId: 'root', status: 'waiting' },
    ...Array.from({ length: 15 }, (_, index) => task('busy-' + index, 'running')),
  ];
}
async function ready(t, layout) {
  const f = await teamFixture({ members: members() }), p = f.createPane({ teamLayout: layout });
  t.after(() => p.dispose()); await settle(); await settle();
  return { f, p };
}

for (const layout of ['board', 'list']) {
  test(`blocked ${layout} filter isolates ended blocked executions without reads or state changes`, async t => {
    const { f, p } = await ready(t, layout), select = byKey(p, 'team-state-filter');
    const records = JSON.stringify(f.card.members), calls = f.calls.length, selected = p.selected;
    assert.equal(byKey(p, 'team-compact-count').getAttribute('aria-label'), '团队任务 26 个，15 运行中，1 启动中，3 待回复');
    assert.equal(byKey(p, 'member:task:starting').querySelector('.team-task-state').textContent, '启动中');
    assert.ok(select.querySelectorAll('option').some(option => option.getAttribute('value') === 'blocked' && option.textContent === '受阻'));
    select.focus(); choose(f, p, 'blocked');
    const expected = ['task:' + current, 'task:blocked-question'];
    if (layout === 'list') expected.push('task:parent');
    assert.deepEqual(rowIDs(p).sort(), expected.sort());
    assert.equal(byKey(p, 'team-match-count').textContent, '匹配 2 个任务');
    assert.equal(byKey(p, 'member:task:' + previous), null, 'the old blocked execution is not another match');
    assert.equal(select.title, '已结束且汇报受阻、需要人工处理的最新任务');
    assert.equal(select.getAttribute('aria-description'), select.title);
    assert.equal(select._on.keydown, undefined, 'native select retains its keyboard interaction');
    assert.equal(byKey(p, 'team-state-filter'), select); assert.equal(f.context.document.activeElement, select);
    assert.equal(p.selected, selected); assert.equal(JSON.stringify(f.card.members), records);
    assert.equal(f.calls.length, calls, 'filtering performs no reads, acknowledgements or other API calls');

    search(f, p, 'API dependency');
    assert.equal(byKey(p, 'team-match-count').textContent, '匹配 1 个任务');
    if (layout === 'list') assert.match(byKey(p, 'member:task:parent').getAttribute('aria-label'), /父级路径，不计入匹配/);
    else assert.equal(byKey(p, 'member:task:' + current).dataset.execution, current);
    assert.equal(f.calls.length, calls);
    f.dispatch(byKey(p, 'member:task:' + current), 'click'); await settle();
    assert.equal(p.selected, 'task:' + current); assert.equal(p.member.data.id, 'task:' + current);
    assert.deepEqual(f.calls.filter(call => call[0] === 'member').at(-1).slice(0, 4),
      ['member', 'fixture', 'lead', 'task:' + current]);
    assert.equal(JSON.stringify(f.card.members), records, 'opening a blocked execution does not consume its messages');
  });

  test(`blocked ${layout} feed updates counts without replacing selected detail or creating resources`, async t => {
    const { f, p } = await ready(t, layout);
    choose(f, p, 'blocked'); search(f, p, 'API dependency');
    f.dispatch(byKey(p, 'member:task:' + current), 'click'); await settle();
    const content = byKey(p, 'member-content'), detail = byKey(p, 'team-selection');
    const select = byKey(p, 'team-state-filter'); detail.scrollTop = 71; select.focus();
    const calls = f.calls.length;
    f.card.members = f.card.members.map(member => member.task?.id === current
      ? { ...member, task: { ...member.task, outcome: 'reported_done' } } : member);
    p.onAgents(new Set(['lead']));
    assert.equal(byKey(p, 'member:task:' + current), null);
    assert.equal(byKey(p, 'team-match-count').textContent, '匹配 0 个任务');
    assert.equal(p.selected, 'task:' + current); assert.equal(byKey(p, 'member-content'), content);
    assert.equal(detail.scrollTop, 71); assert.equal(f.context.document.activeElement, select);
    assert.equal(f.calls.length, calls, 'feed/filter work does not create resources or acknowledge messages');
    f.dispatch(byKey(p, 'team-filter-reset'), 'click');
    assert.equal(p.teamStateFilter, 'all'); assert.equal(p.teamQuery, '');
    assert.equal(p.selected, 'task:' + current); assert.equal(byKey(p, 'member-content'), content);
    assert.equal(f.calls.length, calls);
  });
}
