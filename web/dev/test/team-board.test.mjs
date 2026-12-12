import test from 'node:test';
import assert from 'node:assert/strict';
import { TEAM_BOARD_LANES, normalTeamResult, teamBoardLane, teamMemberState } from '../../js/team-board-model.js';
import { leadBadge, workerCounts } from '../../js/lead-badge-model.js';
import { teamFixture, memberDetail, settle } from '../team-workspace-fixture.mjs';

const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);
const cards = (p) => p.body.querySelectorAll('.team-worker-card');
const laneOf = (p, id) => byKey(p, 'member:' + id)?.dataset.lane;
const task = (id, state, outcome = 'running', extra = {}) => ({
  id: 'task:' + id, name: `任务 ${id}`, parentId: 'root', depth: 1,
  status: ['failed', 'crashed'].includes(state) ? 'error' : state === 'done' ? 'complete' : 'active',
  ended: state === 'done' ? '2026-11-15T01:00:00Z' : '0001-01-01T00:00:00Z', cli: 'Codex',
  task: { id, taskID: id, latest: id, round: 1, rounds: 1, state, outcome, cli: 'Codex', model: 'gpt-6.1-sol' }, ...extra,
});

test('worker lanes are mutually exclusive and reported_done never means accepted', () => {
  const waiting = task('wait', 'running', 'blocked');
  waiting.task.question = { question: { text: '请确认范围' } };
  const blocked = task('blocked', 'done', 'blocked'); blocked.task.blockers = ['需要 Lead 决定'];
  const automatic = task('automatic', 'done', 'blocked'); automatic.task.autoPending = true;
  const cases = [
    [task('queued', 'queued'), 'waiting'], [waiting, 'waiting'], [blocked, 'attention'], [automatic, 'waiting'],
    [task('running', 'running'), 'running'], [task('starting', 'starting'), 'running'],
    [task('warning', 'running', 'protocol_error'), 'running'],
    [task('failed', 'failed', 'failed'), 'attention'], [task('crashed', 'crashed', 'failed'), 'attention'],
    [task('partial', 'done', 'partial'), 'attention'], [task('protocol', 'done', 'protocol_error'), 'attention'],
    [task('unreported', 'done', 'unreported'), 'attention'], [task('unsupported', 'done', 'unsupported'), 'attention'],
    [task('unknown', 'unknown', 'protocol_error'), 'attention'],
    [task('done', 'done', 'reported_done'), 'reported'], [task('cancelled', 'cancelled', 'cancelled'), 'ended'],
    [{ id: 'native-wait', status: 'waiting' }, 'waiting'], [{ id: 'native-queue', status: 'pending' }, 'waiting'],
    [{ id: 'native-run', status: 'active' }, 'running'], [{ id: 'native-error', status: 'error' }, 'attention'],
    [{ id: 'native-unknown', status: 'unknown' }, 'attention'], [{ id: 'native-done', status: 'complete' }, 'ended'],
  ];
  assert.deepEqual(TEAM_BOARD_LANES.map((lane) => lane.key), ['waiting', 'running', 'attention', 'reported', 'ended']);
  for (const [member, expected] of cases) {
    const actual = teamBoardLane(member);
    assert.equal(actual, expected, member.id);
    assert.equal(TEAM_BOARD_LANES.filter((lane) => lane.key === actual).length, 1, 'exactly one lane');
  }
  const reported = task('reported', 'done', 'reported_done');
  assert.equal(normalTeamResult(reported), true);
  assert.equal(teamMemberState(reported).text, '已汇报');
  assert.notEqual(teamMemberState(reported).text, '已完成');
  for (const state of ['unconfirmed', 'failed', 'timeout']) {
    const review = task('review-' + state, 'done', 'reported_done');
    review.task.check = { state };
    assert.equal(teamBoardLane(review), 'attention');
    assert.equal(normalTeamResult(review), true, 'report provenance remains visible beside the review problem');
  }
});

test('continued blocked rounds keep their historical outcome without waiting for another reply', () => {
  const previous = task('old', 'done', 'blocked');
  previous.task = { ...previous.task, taskID: 'family', latest: 'new', round: 1, rounds: 2,
    next: ['new'], blockers: ['已由后继轮次继续处理'] };
  const latest = task('new', 'running');
  latest.task = { ...latest.task, taskID: 'family', round: 2, rounds: 2, prev: 'old' };
  assert.deepEqual(teamMemberState(previous), { text: 'worker 受阻', tone: 'bad' });
  assert.deepEqual(teamMemberState(latest), { text: '执行中', tone: 'running' });
  const current = task('current', 'done', 'blocked');
  current.task.blockers = ['仍等待 Lead 决定'];
  assert.deepEqual(teamMemberState(current), { text: '待回复', tone: 'waiting' });
});

function boardMembers() {
  const wait = task('wait', 'running', 'blocked', { name: '等待验收范围' });
  wait.task.question = { question: { text: '请确认看板验收范围' } };
  const blocked = task('blocked', 'done', 'blocked', { name: '终态受阻' });
  blocked.task.blockers = ['等待 Lead 决策'];
  const parent = task('parent', 'done', 'reported_done', { name: '父级已汇报' });
  const child = task('partial', 'done', 'partial', { name: '子任务部分完成', parentId: 'task:parent', depth: 2 });
  const running = task('running', 'running', 'running', { name: '正在修复看板' });
  running.task.progress = '已完成状态映射，正在验证准确轮次';
  const latest = task('latest', 'running', 'running', { name: '最新轮次任务' });
  latest.task = { ...latest.task, taskID: 'family', round: 2, rounds: 2 };
  const older = task('older', 'done', 'reported_done', { name: '旧轮次任务' });
  older.task = { ...older.task, taskID: 'family', round: 1, rounds: 2, latest: 'latest' };
  return [
    parent, child, wait, blocked, running, latest, older,
    task('queued', 'queued', 'running', { name: '等待重活名额' }),
    task('failed', 'failed', 'failed', { name: '执行失败' }),
    task('protocol', 'done', 'protocol_error', { name: '协议结果异常' }),
    task('done', 'done', 'reported_done', { name: '已汇报未验收' }),
    task('cancelled', 'cancelled', 'cancelled', { name: '已取消任务' }),
  ];
}

async function boardFixture(t, members = boardMembers()) {
  const f = await teamFixture({ members }), p = f.createPane({ teamLayout: 'board' });
  t.after(() => p.dispose()); await settle(); await settle();
  return { f, p };
}

test('starting-only team header and board distinguish running from startup', async (t) => {
  const { f, p } = await boardFixture(t, [task('starting', 'starting')]);
  const header = p.body.querySelectorAll('.team-count').filter((el) => !el.classList.contains('team-compact-count'));
  assert.deepEqual(header.map((el) => el.textContent), ['0 运行中', '1 启动中', '0 待回复']);
  const lane = p.body.querySelectorAll('.team-lane').find((el) => el.dataset.lane === 'running');
  assert.equal(lane.querySelector('h3').textContent, '运行 / 启动');
  assert.equal(lane.querySelector('.ov-lane-count').textContent, '1');
  assert.equal(leadBadge(f.card).count, 0);
  const compact = byKey(p, 'team-compact-count');
  assert.equal(compact.title, '团队任务 1 个，0 运行中，1 启动中，0 待回复');
  assert.equal(compact.getAttribute('aria-label'), compact.title);
});

test('team totals preserve queued, waiting, latest family, models and child levels', async (t) => {
  const older = task('older', 'running');
  older.task = { ...older.task, taskID: 'family', latest: 'latest', round: 1, rounds: 2 };
  const latest = task('latest', 'starting');
  latest.task = { ...latest.task, taskID: 'family', prev: 'older', round: 2, rounds: 2, model: 'gpt-6-astra' };
  const child = task('child', 'running', 'running', { parentId: 'task:older', depth: 2 });
  const waiting = task('waiting', 'running');
  waiting.task.question = { question: { text: '等待 Lead 确认' } };
  const { f, p } = await boardFixture(t, [older, latest, child, task('queued', 'queued'), waiting, task('done', 'done', 'reported_done')]);
  const header = () => p.body.querySelectorAll('.team-count').filter((el) => !el.classList.contains('team-compact-count')).map((el) => el.textContent);
  const laneCount = (key) => p.body.querySelectorAll('.team-lane').find((el) => el.dataset.lane === key).querySelector('.ov-lane-count').textContent;
  assert.deepEqual(header(), ['1 运行中', '1 启动中', '1 待回复']);
  assert.equal(laneCount('running'), '2');
  assert.equal(laneCount('waiting'), '2', 'queued and a running question stay outside the running/startup lane');
  assert.equal(cards(p).length, 5, 'the old execution contributes no additional family');
  assert.equal(byKey(p, 'member:task:older'), null);
  assert.equal(byKey(p, 'member:task:latest').querySelector('.team-worker-model').textContent, 'gpt-6-astra');
  assert.equal(byKey(p, 'member:task:child').querySelector('.team-worker-model').textContent, 'gpt-6.1-sol');
  assert.match(byKey(p, 'member:task:child').querySelector('.team-worker-level').textContent, /L2/);
  assert.equal(leadBadge(f.card).count, 1);
  assert.deepEqual(workerCounts(f.card), { running: 1, starting: 1, queued: 1, waiting: 1 });
  assert.equal(leadBadge(f.card).title, '主 Agent（Lead），主数字仅统计运行中成员，不含启动中、排队或待回复；运行中1个，启动中1个，排队1个，待回复1个');
  const calls = f.calls.length;
  f.card.members = f.card.members.map((m) => m.id === latest.id ? { ...m, task: { ...m.task, state: 'running' } } : m);
  p.onAgents(new Set(['lead']));
  assert.deepEqual(header(), ['2 运行中', '0 启动中', '1 待回复']);
  assert.equal(laneCount('running'), '2');
  assert.equal(leadBadge(f.card).count, 2);
  f.card.members = f.card.members.map((m) => m.id === latest.id ? { ...m, task: { ...m.task, state: 'queued' } } : m);
  p.onAgents(new Set(['lead']));
  assert.deepEqual(header(), ['1 运行中', '0 启动中', '1 待回复']);
  assert.equal(laneCount('running'), '1');
  assert.equal(laneCount('waiting'), '3');
  assert.equal(leadBadge(f.card).count, 1);
  assert.equal(f.calls.length, calls, 'lifecycle counts update from the existing feed without new reads');
});

test('default board shows every real state and opens the card execution, not an older/latest substitute', async (t) => {
  const { f, p } = await boardFixture(t);
  assert.ok(byKey(p, 'team-board'));
  assert.equal(byKey(p, 'team-outline').getAttribute('role'), 'region');
  assert.equal(byKey(p, 'team-layout-board').getAttribute('aria-pressed'), 'true');
  assert.equal(byKey(p, 'team-layout-list').getAttribute('aria-pressed'), 'false');
  assert.equal(byKey(p, 'team-view-mode').getAttribute('hidden'), '');
  assert.equal(cards(p).length, 11, 'latest family replaces its old round; no other state is folded');
  assert.equal(byKey(p, 'member:task:older'), null);
  assert.equal(byKey(p, 'member:task:latest').dataset.execution, 'latest');
  assert.equal(laneOf(p, 'task:queued'), 'waiting');
  assert.equal(laneOf(p, 'task:wait'), 'waiting');
  assert.equal(laneOf(p, 'task:running'), 'running');
  assert.equal(laneOf(p, 'task:blocked'), 'attention');
  assert.equal(laneOf(p, 'task:partial'), 'attention');
  assert.equal(laneOf(p, 'task:failed'), 'attention');
  assert.equal(laneOf(p, 'task:protocol'), 'attention');
  assert.equal(laneOf(p, 'task:done'), 'reported');
  assert.equal(laneOf(p, 'task:parent'), 'reported');
  assert.equal(laneOf(p, 'task:cancelled'), 'ended');
  assert.match(byKey(p, 'member:task:running').textContent, /Codex/);
  assert.match(byKey(p, 'member:task:running').textContent, /gpt-6.1-sol/);
  assert.match(byKey(p, 'member:task:running').textContent, /已完成状态映射，正在验证准确轮次/);
  assert.match(byKey(p, 'member:task:partial').textContent, /L2/);
  assert.match(byKey(p, 'member:task:done').textContent, /已汇报/);
  assert.match(byKey(p, 'member:task:done').textContent, /未验收 · 未合并/);
  assert.doesNotMatch(byKey(p, 'member:task:done').textContent, /已完成/);
  for (const card of cards(p)) {
    assert.equal(card.getAttribute('draggable'), null);
    assert.equal(card._on.dragstart, undefined);
    assert.equal(card._on.drop, undefined);
  }
  const before = f.calls.length;
  f.dispatch(byKey(p, 'member:task:latest'), 'click'); await settle();
  assert.equal(p.selected, 'task:latest');
  assert.equal(p.member.data.id, 'task:latest');
  assert.deepEqual(f.calls.filter((c) => c[0] === 'member').at(-1).slice(0, 4), ['member', 'fixture', 'lead', 'task:latest']);
  assert.ok(f.calls.length > before, 'only the explicitly selected execution is read');
});

test('long summary is bounded only on the compact card; detail and copy keep the original', async (t) => {
  const member = task('long', 'done', 'reported_done');
  const summary = '结果🙂'.repeat(200), resultText = '完整结果🚀'.repeat(1000);
  member.task.report = { status: 'done', summary };
  const f = await teamFixture({ members: [member] });
  f.state.member = async () => ({ ...memberDetail(member), result: { text: resultText } });
  const p = f.createPane({ teamLayout: 'board', memberId: member.id });
  t.after(() => p.dispose()); await settle(); await settle();
  const excerpt = [...summary].slice(0, 240).join('');
  const progress = f.walk(byKey(p, 'member:' + member.id)).find((node) => node.tagName === 'div' && node.textContent.startsWith('worker 汇报：'));
  assert.ok(progress, 'compact progress exists');
  assert.equal(progress.textContent, 'worker 汇报：' + excerpt + '…');
  const content = byKey(p, 'member-content');
  assert.ok(content.textContent.includes(summary), 'detail keeps the complete report summary');
  const copies = [];
  f.context.navigator.clipboard = { writeText: async (text) => { copies.push(text); } };
  const result = f.walk(content).find((node) => node.classList?.contains('dr-result'));
  const copy = f.walk(result).find((node) => node.tagName === 'button' && node.textContent === '复制');
  await f.dispatch(copy, 'click'); await settle();
  assert.deepEqual(copies, [resultText], 'copy uses the unabridged result text');
});

test('board/list switches retain selection, detail reading and independent board scroll', async (t) => {
  const { f, p } = await boardFixture(t);
  p.openMember('task:latest'); await settle();
  const content = byKey(p, 'member-content'), detail = byKey(p, 'team-selection'), outline = byKey(p, 'team-outline');
  detail.scrollTop = 120; outline.scrollTop = 33; outline.scrollLeft = 77;
  const calls = f.calls.length;
  f.dispatch(byKey(p, 'team-layout-list'), 'click');
  assert.equal(p.teamLayout, 'list');
  assert.equal(byKey(p, 'team-board'), null);
  assert.equal(byKey(p, 'member:task:latest').getAttribute('aria-selected'), 'true');
  assert.equal(byKey(p, 'member-content'), content);
  assert.equal(detail.scrollTop, 120);
  assert.equal(byKey(p, 'team-view-mode').getAttribute('hidden'), null);
  f.dispatch(byKey(p, 'team-layout-board'), 'click');
  assert.equal(p.teamLayout, 'board');
  assert.ok(byKey(p, 'team-board'));
  assert.equal(byKey(p, 'team-outline'), outline, 'the scroller itself survives layout morphs');
  assert.equal(outline.scrollTop, 33); assert.equal(outline.scrollLeft, 77);
  assert.equal(byKey(p, 'member-content'), content);
  assert.equal(detail.scrollTop, 120);
  assert.equal(p.selected, 'task:latest');
  assert.equal(f.calls.length, calls, 'layout switches issue no team/member/full-text requests');
});

test('board search, attention, unopened and reset compose without extra reads', async (t) => {
  const { f, p } = await boardFixture(t);
  const apiCalls = () => f.calls.filter((c) => ['agent', 'member', 'artifacts'].includes(c[0])).length;
  const calls = apiCalls();
  const search = byKey(p, 'team-search'), filter = byKey(p, 'team-state-filter');
  search.value = '不存在'; f.dispatch(search, 'input');
  assert.equal(cards(p).length, 0);
  assert.equal(byKey(p, 'team-match-count').textContent, '匹配 0 个任务');
  f.dispatch(byKey(p, 'team-filter-reset'), 'click');
  assert.equal(cards(p).length, 11);
  filter.value = 'attention'; f.dispatch(filter, 'change');
  assert.ok(byKey(p, 'member:task:partial'));
  assert.ok(byKey(p, 'member:task:protocol'));
  assert.equal(byKey(p, 'member:task:running'), null);
  filter.value = 'unopened'; f.dispatch(filter, 'change');
  assert.ok(byKey(p, 'member:task:done'));
  assert.ok(byKey(p, 'member:task:parent'));
  assert.equal(byKey(p, 'member:task:queued'), null);
  assert.equal(byKey(p, 'member:task:failed'), null);
  assert.equal(apiCalls(), calls, 'all filters reuse the existing member summary and local browsing record');
});

test('keyboard navigation follows lanes and a live state change moves the same execution card', async (t) => {
  const { f, p } = await boardFixture(t);
  const running = byKey(p, 'member:task:running'), latest = byKey(p, 'member:task:latest');
  f.dispatch(running, 'keydown', { key: 'ArrowDown' }); await settle();
  assert.equal(p.selected, 'task:latest');
  assert.equal(f.context.document.activeElement, latest);
  assert.equal(latest.scrolledIntoView, true);
  f.dispatch(latest, 'keydown', { key: 'ArrowLeft' }); await settle();
  assert.equal(laneOf(p, p.selected), 'waiting');
  const selected = p.selected;
  f.dispatch(byKey(p, 'member:' + selected), 'keydown', { key: 'Enter' }); await settle();
  assert.equal(p.member.data.id, selected);
  p.openMember('task:running'); await settle();
  const content = byKey(p, 'member-content'), calls = f.calls.length;
  f.card.members = f.card.members.map((m) => m.id === 'task:running'
    ? { ...m, status: 'complete', ended: '2026-11-15T02:00:00Z', task: { ...m.task, state: 'done', outcome: 'partial' } } : m);
  p.onAgents(new Set(['lead']));
  assert.equal(laneOf(p, 'task:running'), 'attention');
  assert.match(byKey(p, 'member:task:running').textContent, /部分完成/);
  assert.equal(p.selected, 'task:running');
  assert.equal(byKey(p, 'member-content'), content);
  assert.equal(f.calls.length, calls, 'an existing feed update moves the card without another read');
});
