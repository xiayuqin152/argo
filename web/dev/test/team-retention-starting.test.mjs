import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, memberDetail, deferred, settle } from '../team-workspace-fixture.mjs';
import { workerCounts, leadBadge } from '../../js/lead-badge-model.js';

const coverage = { total: 137, retained: 134, omittedHistory: 261 };
const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);
function roster() {
  const task = (id, state, family = id, latest = id, round = 1, rounds = 1, parent = 'root') => ({
    id: 'task:' + id, name: id, parentId: parent, cli: 'Codex',
    status: state === 'running' ? 'active' : state === 'done' ? 'complete' : 'pending',
    ended: state === 'done' ? '2026-11-17T00:00:00Z' : '0001-01-01T00:00:00Z',
    task: { id, state, outcome: state === 'done' ? 'reported_done' : 'running', taskID: family, latest, round, rounds,
      model: id === 'phase-new' ? 'gpt-6-astra' : 'gpt-6.1-sol', cli: 'Codex', autonomy: 'full' },
  });
  const all = [task('ancestor-old', 'done', 'ancestor', 'ancestor-new', 1, 2), task('ancestor-new', 'done', 'ancestor', 'ancestor-new', 2, 2),
    task('phase-old', 'running', 'phase', 'phase-new', 1, 2, 'task:ancestor-old'),
    task('phase-new', 'starting', 'phase', 'phase-new', 2, 2, 'task:ancestor-old'),
    ...['child', 'running', 'queued', 'waiting'].map((id, i) => task(id, ['starting', 'running', 'queued', 'done'][i], id, id, 1, 1, 'task:phase-old')),
    task('selected-old', 'done', 'selected', 'selected-new', 1, 2, 'task:ancestor-old'),
    task('selected-new', 'done', 'selected', 'selected-new', 2, 2, 'task:ancestor-old')];
  for (const id of ['waiting', 'selected-old']) {
    const m = all.find((m) => m.task.id === id);
    m.task.outcome = 'blocked'; m.task.report = { status: 'blocked', summary: '需要 Lead 决定' };
  }
  // Same bounded roster as the provider test: 8 mandatory executions and 128 latest families.
  const retained = all.slice(0, 8);
  for (let family = 0; family < 130; family++) for (let round = 0; round < 3; round++) {
    const m = task(`history-${family}-${round}`, 'done', `history-${family}`, `history-${family}-2`, round + 1, 3);
    all.push(m);
    if (family >= 2 && round === 2) retained.push(m);
  }
  return { all, retained };
}
const countsInDOM = (p) => ['running', 'starting', 'waiting'].map((state) => p.body.querySelector('.team-heading').querySelector('.' + state).textContent);

test('retention window keeps latest lifecycle counts, Lead and recorded ancestry together', async (t) => {
  const { all, retained } = roster();
  assert.equal(all.length, 400); assert.equal(retained.length, 136);
  const f = await teamFixture({ members: retained }); f.card.memberRetention = coverage;
  const p = f.createPane({ teamLayout: 'board' }); t.after(() => p.dispose());
  await settle(); await settle();
  const calls = f.calls.length;
  for (const [state, outcome, running, starting, queued, waiting] of [
    ['starting', 'running', 1, 2, 1, 1], ['running', 'running', 2, 1, 1, 1], ['queued', 'running', 1, 1, 2, 1],
    ['done', 'blocked', 1, 1, 1, 2], ['done', 'reported_done', 1, 1, 1, 1],
  ]) {
    const m = retained.find((m) => m.task.id === 'phase-new');
    m.task.state = state; m.task.outcome = outcome;
    m.status = state === 'running' ? 'active' : state === 'done' ? 'complete' : 'pending';
    m.task.report = outcome === 'blocked' ? { status: 'blocked', summary: '需要确认' } : null;
    m.ended = state === 'done' ? '2026-11-17T01:00:00Z' : '0001-01-01T00:00:00Z';
    f.card.members = [...retained]; p.onAgents(new Set(['lead']));
    assert.deepEqual(workerCounts(f.card), { running, starting, queued, waiting });
    assert.deepEqual(workerCounts({ run: 'lead', members: all }), workerCounts(f.card), 'window preserves all current counts');
    assert.deepEqual(countsInDOM(p), [`${running} 运行中`, `${starting} 启动中`, `${waiting} 待回复`]);
    assert.equal(leadBadge(f.card).count, running);
    const compact = byKey(p, 'team-compact-count');
    assert.equal(compact.textContent, '×134*');
    assert.match(compact.title, new RegExp(`${starting} 启动中`));
    assert.match(compact.title, /当前保留 134\/137 项任务/);
    assert.equal(compact.getAttribute('aria-label'), compact.title);
    const lane = p.body.querySelectorAll('.team-lane').find((el) => el.dataset.lane === 'running');
    assert.equal(lane.querySelector('h3').textContent, '运行 / 启动');
    assert.equal(lane.querySelector('.ov-lane-count').textContent, String(running + starting));
    assert.equal(byKey(p, 'member:task:phase-old'), null);
  }
  assert.match(byKey(p, 'member:task:child').querySelector('.team-worker-level').textContent, /L3/);
  assert.equal(byKey(p, 'member:task:phase-new').querySelector('.team-worker-model').textContent, 'gpt-6-astra');
  p.teamLayout = 'list'; p.teamStateFilter = 'active'; p.teamQuery = 'child'; p.renderSummary();
  assert.ok(byKey(p, 'member:task:ancestor-new')); assert.ok(byKey(p, 'member:task:phase-new'));
  assert.equal(byKey(p, 'member:task:child').getAttribute('aria-level'), '4');
  assert.equal(retained.find((m) => m.task.id === 'child').parentId, 'task:phase-old');
  assert.deepEqual(countsInDOM(p), ['1 运行中', '1 启动中', '1 待回复']);
  assert.equal(byKey(p, 'team-retention').textContent, '已显示 134/137 · 历史裁剪 261');
  assert.equal(f.calls.length, calls, 'feed changes and filters issue no additional reads');
});

test('selected pruned execution stays exact without replacing current window counts', async (t) => {
  const { all, retained } = roster();
  const f = await teamFixture({ members: retained }); f.card.memberRetention = coverage;
  f.state.member = async (id) => memberDetail(all.find((m) => m.id === id));
  const p = f.createPane({ memberId: 'task:selected-old' }); t.after(() => p.dispose());
  await settle(); await settle();
  const selected = p.member.data;
  assert.equal(selected.task.id, 'selected-old'); assert.equal(selected.task.latest, 'selected-new');
  assert.equal(selected.task.round, 1); assert.equal(selected.task.rounds, 2);
  assert.ok(f.calls.some((c) => c[0] === 'member' && c[3] === 'task:selected-old'));
  f.card.members = retained.map((m) => m.task.id === 'phase-new' ? { ...m, status: 'active', task: { ...m.task, state: 'running' } } : m);
  p.onAgents(new Set(['lead']));
  assert.equal(p.selected, 'task:selected-old'); assert.equal(p.member.data, selected);
  assert.deepEqual(countsInDOM(p), ['2 运行中', '1 启动中', '1 待回复']);
  assert.equal(leadBadge(f.card).count, 2);
  assert.equal(byKey(p, 'team-retention').textContent, '已显示 134/137 · 历史裁剪 261');
});

const rowIDs = (p) => p.body.querySelectorAll('.team-task, .team-worker-card')
  .map((el) => el.dataset.key).filter((key) => key.startsWith('member:')).map((key) => key.slice(7)).sort();
const chooseBlocked = (f, p) => {
  const select = byKey(p, 'team-state-filter'); select.value = 'blocked'; f.dispatch(select, 'change');
};
function assertRetainedToolbar(p, waiting) {
  assert.deepEqual(countsInDOM(p), ['1 运行中', '1 启动中', `${waiting} 待回复`]);
  const compact = byKey(p, 'team-compact-count');
  assert.equal(compact.textContent, '×134*');
  assert.match(compact.title, new RegExp(`团队任务 134 个，1 运行中，1 启动中，${waiting} 待回复`));
  assert.match(compact.title, /当前保留 134\/137 项任务/);
  assert.equal(compact.getAttribute('aria-label'), compact.title);
  assert.equal(byKey(p, 'team-retention').textContent, '已显示 134/137 · 历史裁剪 261');
}

for (const layout of ['board', 'list']) test(`retained blocked ${layout}: latest matches exclude historical executions and contextual ancestors`, async (t) => {
  const { all, retained } = roster();
  const current = retained.find((m) => m.task.id === 'phase-new');
  current.status = 'complete'; current.ended = '2026-11-17T02:00:00Z';
  Object.assign(current.task, { state: 'done', outcome: 'blocked', unacked: 2 });
  // A blocked outcome without an ask matches blocked, but is not waiting.
  const old = retained.find((m) => m.task.id === 'ancestor-old');
  Object.assign(old.task, { outcome: 'blocked', report: { status: 'blocked', summary: '旧轮次受阻' }, unacked: 1 });
  const f = await teamFixture({ members: retained }); f.card.memberRetention = coverage;
  f.state.member = async (id) => memberDetail(all.find((m) => m.id === id));
  const p = f.createPane({ teamLayout: layout, memberId: 'task:selected-old' }); t.after(() => p.dispose());
  await settle(); await settle();
  assert.equal(all.length, 400); assert.equal(retained.length, 136);
  assert.equal(p.member.data.task.id, 'selected-old');
  assert.equal(p.member.data.task.latest, 'selected-new'); assert.equal(p.member.data.task.round, 1);
  const content = byKey(p, 'member-content'), calls = f.calls.length, writes = f.leaves.length;
  const records = JSON.stringify(retained);
  chooseBlocked(f, p);
  assert.equal(byKey(p, 'team-match-count').textContent, '匹配 2 个任务');
  assert.deepEqual(rowIDs(p), (layout === 'board' ? ['task:phase-new', 'task:waiting']
    : ['task:ancestor-new', 'task:phase-new', 'task:waiting']).sort());
  assertRetainedToolbar(p, 1);
  assert.equal(leadBadge(f.card).count, 1);
  assert.deepEqual(workerCounts(f.card), workerCounts({ run: 'lead', members: all }));
  assert.equal(p.selected, 'task:selected-old'); assert.equal(byKey(p, 'member-content'), content);
  assert.equal(f.calls.length, calls); assert.equal(f.leaves.length, writes);
  if (layout === 'list') {
    assert.match(byKey(p, 'member:task:ancestor-new').getAttribute('aria-label'), /父级路径，不计入匹配/);
    assert.equal(byKey(p, 'member:task:waiting').getAttribute('aria-level'), '4');
  } else assert.equal(byKey(p, 'member:task:phase-new').dataset.execution, 'phase-new');

  f.dispatch(byKey(p, 'member:task:phase-new'), 'click'); await settle();
  assert.equal(p.selected, 'task:phase-new');
  assert.equal(p.member.data.task.id, 'phase-new'); assert.equal(p.member.data.task.latest, 'phase-new');
  assert.equal(p.member.data.task.round, 2); assert.equal(p.member.data.task.rounds, 2);
  assert.deepEqual(f.calls.filter((c) => c[0] === 'member').at(-1).slice(0, 4), ['member', 'fixture', 'lead', 'task:phase-new']);
  const selected = p.member.data, readsAfterOpen = f.calls.length, writesAfterOpen = f.leaves.length;
  const search = byKey(p, 'team-search'); search.value = 'waiting'; f.dispatch(search, 'input');
  assert.equal(byKey(p, 'team-match-count').textContent, '匹配 1 个任务');
  assert.deepEqual(rowIDs(p), (layout === 'board' ? ['task:waiting']
    : ['task:ancestor-new', 'task:phase-new', 'task:waiting']).sort());
  if (layout === 'list') assert.match(byKey(p, 'member:task:phase-new').getAttribute('aria-label'), /父级路径，不计入匹配/);
  assert.equal(p.selected, 'task:phase-new'); assert.equal(p.member.data, selected);
  assert.equal(f.calls.length, readsAfterOpen); assert.equal(f.leaves.length, writesAfterOpen);
  assert.equal(JSON.stringify(retained), records, 'filtering and opening preserve records and unacked messages');
  assertRetainedToolbar(p, 1);
});

for (const published of [false, true]) for (const [layout, hide] of [['board', 'pane'], ['list', 'page']]) test(`${published ? 'published snapshot ' : ''}retained blocked ${layout}: ${hide} hide defers DOM and reveals the exact selected history and latest waiting model`, async (t) => {
  const { all, retained } = roster();
  const f = await teamFixture({ members: retained }); f.card.memberRetention = coverage;
  if (published) f.memberSnapshots.prepareAgentMembers([f.card]);
  const originalMembers = f.card.members, originalCounts = f.memberSnapshots.workerCounts(f.card);
  const p = f.createPane({ teamLayout: layout, memberId: 'task:phase-new' }); t.after(() => p.dispose());
  await settle(); await settle(); chooseBlocked(f, p);
  assert.equal(byKey(p, 'team-match-count').textContent, '匹配 1 个任务');
  const reply = deferred();
  f.state.member = () => reply.promise;
  p.openMember('task:selected-old'); // Its exact response may arrive after the pane hides.
  const selected = { ...memberDetail(all.find((m) => m.task.id === 'selected-old')), assigned: '历史选择已收到最新待回复详情' };
  let nodes = 0;
  for (const method of ['createElement', 'createElementNS']) {
    const original = f.context.document[method];
    f.context.document[method] = (...args) => { nodes++; return original(...args); };
  }
  const visible = (value) => {
    if (hide === 'page') {
      f.context.document.hidden = !value; f.context.document.visibilityState = value ? 'visible' : 'hidden';
      f.context.document.dispatchEvent({ type: 'visibilitychange' });
    } else p.el.offsetParent = value ? {} : null;
    p.refit();
  };
  visible(false);
  const keys = ['team-outline', 'team-selection', 'team-state-filter', 'team-compact-count'];
  const elements = keys.map((key) => byKey(p, key)), bodyText = p.body.textContent, headerText = p.nameEl.textContent;
  const before = { nodes, calls: f.calls.length, writes: f.leaves.length };
  const updated = published ? structuredClone(retained) : retained;
  const current = updated.find((m) => m.task.id === 'phase-new');
  current.status = 'complete'; current.ended = '2026-11-17T03:00:00Z';
  Object.assign(current.task, { state: 'done', outcome: 'blocked', report: { status: 'blocked', summary: '最新轮次等待决定' }, unacked: 3 });
  let publishedMembers, publishedCounts;
  for (let i = 0; i < 12; i++) {
    const before = { ...f.card };
    f.card.title = `保留窗口最新待回复-${i}`; f.card.state = 'waiting';
    f.card.members = published ? structuredClone(updated) : [...updated];
    if (published) {
      f.memberSnapshots.prepareAgentMembers([f.card], [before]);
      const counts = f.memberSnapshots.workerCounts(f.card);
      if (i === 0) {
        assert.notEqual(f.card.members, originalMembers);
        assert.notEqual(counts, originalCounts);
        publishedMembers = f.card.members; publishedCounts = counts;
      } else {
        assert.equal(f.card.members, publishedMembers, 'identical hidden responses share the same snapshot');
        assert.equal(counts, publishedCounts, 'the team caller reuses the published count object');
      }
      assert.ok(Object.isFrozen(f.card.members[0].task));
      assert.equal(f.card.members.length, retained.length, 'publication preserves retained history');
    }
    p.onAgents(new Set(['lead']));
  }
  reply.resolve(selected); await settle(); await settle();
  assert.equal(p.member.data, selected); assert.equal(p.selected, 'task:selected-old');
  assert.equal(p.agent.state, 'waiting'); assert.equal(p.agent.title, '保留窗口最新待回复-11');
  assert.equal(p.needsRefresh, true); assert.equal(p.needsRender, true); assert.equal(p.needsHeader, true);
  assert.equal(nodes, before.nodes, 'hidden feed and in-flight history completion construct no DOM');
  assert.equal(f.calls.length, before.calls, 'hidden feed and completed read start no secondary reads');
  assert.equal(f.leaves.length, before.writes);
  assert.equal(p.body.textContent, bodyText); assert.equal(p.nameEl.textContent, headerText);
  keys.forEach((key, i) => assert.equal(byKey(p, key), elements[i]));

  f.state.member = async () => selected;
  visible(true); p.ensureOpen(); await settle(); await settle();
  assert.match(p.nameEl.textContent, /保留窗口最新待回复-11/);
  assert.equal(p.selected, 'task:selected-old'); assert.equal(p.member.data, selected);
  assert.equal(selected.task.id, 'selected-old'); assert.equal(selected.task.latest, 'selected-new');
  assert.equal(selected.task.round, 1); assert.equal(selected.task.rounds, 2);
  assert.match(byKey(p, 'member-content').textContent, /历史选择已收到最新待回复详情/);
  assert.equal(byKey(p, 'member-content')._member.data, selected);
  keys.forEach((key, i) => assert.equal(byKey(p, key), elements[i], 'reveal retains the keyed workspace DOM'));
  assert.equal(p.teamStateFilter, 'blocked'); assert.equal(byKey(p, 'team-match-count').textContent, '匹配 2 个任务');
  assert.equal(byKey(p, 'member:task:selected-old'), null, 'selected history never joins the latest-family filter');
  assert.equal(byKey(p, 'member:task:phase-old'), null, 'retained ancestor execution never becomes another match');
  assertRetainedToolbar(p, 2);
  assert.deepEqual(workerCounts(f.card), { running: 1, starting: 1, queued: 1, waiting: 2 });
  assert.equal(leadBadge(f.card).count, 1);
  const reads = f.calls.slice(before.calls);
  assert.equal(reads.filter((c) => c[0] === 'agent').length, 1);
  assert.equal(reads.filter((c) => c[0] === 'artifacts').length, 1);
  assert.deepEqual(reads.filter((c) => c[0] === 'member').map((c) => c[3]), ['task:selected-old']);
  assert.equal(reads.length, 3); assert.equal(f.leaves.length, before.writes);
  assert.equal(current.task.unacked, 3);
  if (published) {
    assert.equal(f.memberSnapshots.workerCounts(f.card), publishedCounts, 'reveal and exact-history selection keep the shared cache');
    assert.equal(originalMembers.find(m => m.task.id === 'phase-new').task.state, 'starting');
    assert.equal(originalCounts.starting, 2, 'the old snapshot is unchanged');
  }
  t.diagnostic(JSON.stringify({ layout, hide, published, executions: all.length, retained: retained.length, events: 12,
    hiddenDOM: 0, hiddenReads: 0, resumedReads: reads.length, selected: p.selected, blocked: 2, running: 1, starting: 1, waiting: 2 }));
});
