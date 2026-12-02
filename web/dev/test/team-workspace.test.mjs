import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, settle, deferred, sampleMembers, memberDetail } from '../team-workspace-fixture.mjs';

const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);
const button = (p, label) => p.body.querySelectorAll('button').find((el) => el.textContent.includes(label));
const source = process.env.ARGO_TEAM_AGENTS_SOURCE;

test('summary workers are visible while the full session request is pending', async () => {
  const f = await teamFixture({ agentsSource: source }), wait = deferred();
  f.state.agent = () => wait.promise;
  const p = f.createPane();
  await settle();
  const text = p.body.textContent;
  const visible = !!byKey(p, 'member:task:fixture-0');
  wait.resolve(f.detail()); await settle(); await settle(); p.dispose();
  assert.equal(visible, true, 'feed worker must render before session detail resolves');
  assert.match(text, /12 运行中/);
  assert.match(text, /确认布局验收范围/);
});

test('artifacts never block publishing the team detail or member read', async () => {
  const f = await teamFixture({ agentsSource: source }), wait = deferred();
  f.state.artifacts = () => wait.promise;
  const p = f.createPane();
  await settle(); await settle();
  const published = p.detail?.id;
  const visible = !!byKey(p, 'member:task:fixture-0');
  const memberRead = f.calls.some((c) => c[0] === 'member');
  wait.resolve([]); await settle(); p.dispose();
  assert.equal(published, 'root', 'publish detail before artifacts complete');
  assert.equal(visible, true);
  assert.equal(memberRead, true);
});

test('session and member failures keep the outline and expose real retry actions', async () => {
  const f = await teamFixture();
  f.state.agent = async () => { throw new Error('session unavailable'); };
  f.state.member = async () => { throw new Error('member unavailable'); };
  const p = f.createPane(); await settle(); await settle();
  assert.ok(byKey(p, 'member:task:fixture-0'));
  assert.equal(p.detailError, 'session unavailable');
  assert.doesNotMatch(p.body.textContent, /会话详情读取失败/);
  assert.match(p.body.textContent, /member unavailable/);
  f.state.agent = null; f.state.member = null;
  await f.dispatch(button(p, '重试'), 'click'); await settle(); await settle();
  assert.ok(p.member.data, 'member retry is independent of the Lead request');
  p.back(); await settle(); await settle();
  assert.equal(p.detail.id, 'root');
  assert.doesNotMatch(p.body.textContent, /session unavailable|member unavailable/);
  assert.match(p.body.textContent, /目标|最近动作|过程|改动与结果/);
  p.dispose();
});

test('artifacts failure is reported in Lead details and cannot hide workers', async () => {
  const f = await teamFixture();
  f.state.artifacts = async () => { throw new Error('artifact unavailable'); };
  const p = f.createPane(); await settle(); await settle();
  assert.ok(byKey(p, 'member:task:fixture-0'));
  p.back();
  assert.match(p.body.textContent, /产物列表读取失败：artifact unavailable/);
  assert.match(p.body.textContent, /Lead · argo/);
  p.dispose();
});

test('click, arrow and Enter select real member details; history stays folded by default', async () => {
  const f = await teamFixture();
  const p = f.createPane(); await settle(); await settle();
  assert.equal(p.selected, 'task:fixture-wait', 'waiting member is the initial selection');
  assert.equal(p.body.querySelectorAll('.team-task')[1].dataset.key, 'member:task:fixture-wait', 'waiting task is prominent in the outline');
  assert.equal(p.body.querySelectorAll('.team-task').length, 14, 'Lead plus 12 running and one waiting');
  assert.equal(byKey(p, 'member:task:fixture-12'), null, '140 historical families are folded');
  const row = byKey(p, 'member:task:fixture-0');
  byKey(p, 'team-selection').scrollTop = 120;
  f.dispatch(row, 'click'); await settle();
  assert.equal(p.selected, 'task:fixture-0');
  assert.equal(p.member.data.id, 'task:fixture-0');
  assert.equal(byKey(p, 'team-selection').scrollTop, 0, 'a new selection starts at its goal');
  assert.equal(byKey(p, 'member:task:fixture-0').getAttribute('aria-selected'), 'true');
  assert.match(byKey(p, 'team-selection').textContent, /修复团队首屏加载/);
  f.dispatch(byKey(p, 'member:task:fixture-0'), 'keydown', { key: 'ArrowDown' }); await settle();
  assert.equal(p.selected, 'task:fixture-2', 'arrow follows visible child order');
  assert.equal(byKey(p, 'member:task:fixture-2').scrolledIntoView, true);
  f.dispatch(byKey(p, 'member:task:fixture-1'), 'keydown', { key: 'Enter' }); await settle();
  assert.equal(p.member.data.id, 'task:fixture-1');
  f.dispatch(button(p, '展开已完成历史'), 'click');
  assert.equal(p.body.querySelectorAll('.team-task').length, 154);
  assert.ok(byKey(p, 'member:task:fixture-12'));
  assert.equal(f.calls.filter((c) => c[0] === 'agent').length, 1, 'outline actions do not refetch the full team');
  p.dispose();
});

test('filtered outline retains a keyboard entrance and treats task text as text', async () => {
  const members = sampleMembers();
  members[0].name = '<img src=x onerror="alert(1)">完整任务名称';
  const f = await teamFixture({ members }), p = f.createPane(); await settle(); await settle();
  assert.match(byKey(p, 'member:task:fixture-0').textContent, /<img src=x/);
  assert.equal(byKey(p, 'member:task:fixture-0').querySelector('img'), null);
  const search = byKey(p, 'team-search'); search.value = '完整任务名称'; f.dispatch(search, 'input');
  assert.equal(byKey(p, 'member:task:fixture-wait'), null);
  assert.equal(byKey(p, 'team-lead').getAttribute('tabindex'), '0');
  f.dispatch(byKey(p, 'team-lead'), 'keydown', { key: 'ArrowDown' }); await settle();
  assert.equal(p.member.data.id, 'task:fixture-0');
  assert.equal(byKey(p, 'member:task:fixture-0').getAttribute('tabindex'), '0');
  p.dispose();
});

test('hierarchy fold, search, family latest and history details preserve truthful records', async () => {
  const members = sampleMembers(12, 140), older = { ...members[0], id: 'task:older', task: { ...members[0].task, id: 'older', round: 1, rounds: 2, latest: 'fixture-0', state: 'done' } };
  members[0].task = { ...members[0].task, round: 2, rounds: 2 };
  members.push(older, { id: 'orphan', name: '独立任务', status: 'active', cli: 'Codex' });
  const f = await teamFixture({ members }), p = f.createPane(); await settle(); await settle();
  assert.equal(byKey(p, 'member:task:older'), null);
  assert.equal(byKey(p, 'member:task:fixture-2').getAttribute('aria-level'), '3');
  assert.doesNotMatch(byKey(p, 'member:orphan').textContent, /父级|层级|coder|reviewer/);
  const disclosure = byKey(p, 'member:task:fixture-0').querySelector('button');
  f.dispatch(disclosure, 'click'); assert.equal(byKey(p, 'member:task:fixture-2'), null);
  f.dispatch(disclosure, 'click'); assert.ok(byKey(p, 'member:task:fixture-2'));
  const search = byKey(p, 'team-search'); search.value = '整合工作区'; f.dispatch(search, 'input');
  assert.ok(byKey(p, 'member:task:fixture-0'), 'search retains the real ancestor');
  assert.ok(byKey(p, 'member:task:fixture-2'));
  search.value = ''; f.dispatch(search, 'input');
  p.openMember('task:fixture-0'); await settle();
  assert.match(byKey(p, 'team-selection').textContent, /历史轮次 · 1/);
  f.dispatch(button(p, '第 1 轮'), 'click'); await settle();
  assert.equal(p.selected, 'task:older');
  assert.equal(p.member.data.id, 'task:older');
  assert.equal(byKey(p, 'member:task:older'), null, 'old rounds exist only in details');
  assert.equal(byKey(p, 'member:task:fixture-0').getAttribute('aria-selected'), 'true');
  p.dispose();
});

test('three renamed rounds keep latest, family and owner searchable without changing hierarchy or clicks', async () => {
  const members = sampleMembers(3, 0), latest = members[0];
  const first = { ...latest, id: 'task:first', name: '首轮修复目标', cli: 'Claude',
    task: { ...latest.task, id: 'first', taskID: 'first', round: 1, rounds: 3, latest: 'fixture-0', state: 'done', outcome: 'reported_done', cli: 'Claude' } };
  const second = { ...latest, id: 'task:second', name: '第二轮审查目标', cli: 'Codex',
    task: { ...latest.task, id: 'second', taskID: 'first', round: 2, rounds: 3, latest: 'fixture-0', state: 'done', outcome: 'reported_done', cli: 'Codex' } };
  latest.name = '当轮整合目标'; latest.cli = 'Kimi';
  latest.task = { ...latest.task, taskID: 'first', round: 3, rounds: 3, cli: 'Kimi' };
  members[1].name = '当轮整合目标'; // same title, different TaskID/family
  members.push(second, first); // deliberately not round order
  const f = await teamFixture({ members }), p = f.createPane(); await settle(); await settle();
  const current = byKey(p, 'member:task:fixture-0'), sameName = byKey(p, 'member:task:fixture-1');
  assert.equal(current.querySelector('.team-task-name').textContent, '当轮整合目标');
  assert.equal(current.querySelector('.team-task-name').title, '原任务：首轮修复目标');
  assert.equal(current.querySelector('.team-task-owner').textContent, 'Kimi');
  assert.equal(sameName.querySelector('.team-task-name').textContent, '当轮整合目标');
  assert.equal(sameName.querySelector('.team-task-name').title, '', 'same first/latest name has no redundant family hint');
  assert.equal(byKey(p, 'member:task:fixture-2').getAttribute('aria-level'), '3', 'real parent depth is unchanged');
  assert.equal(current.querySelectorAll('.team-task-name, .team-task-meta').length, 2, 'title uses the existing one-line regions');
  assert.equal(p.body.querySelectorAll('.team-count').find((el) => el.textContent.endsWith('运行中')).textContent, '3 运行中', 'three rounds still count as one family');

  const search = byKey(p, 'team-search');
  search.value = '首轮修复目标'; f.dispatch(search, 'input');
  assert.ok(byKey(p, 'member:task:fixture-0'), 'family name matches the latest row');
  assert.equal(byKey(p, 'member:task:fixture-1'), null);
  search.value = '当轮整合目标'; f.dispatch(search, 'input');
  assert.ok(byKey(p, 'member:task:fixture-0'));
  assert.ok(byKey(p, 'member:task:fixture-1'), 'current title matches each same-named family');
  search.value = 'Kimi'; f.dispatch(search, 'input');
  assert.ok(byKey(p, 'member:task:fixture-0'), 'latest owner matches');
  assert.equal(byKey(p, 'member:task:fixture-1'), null);
  search.value = '整合工作区两栏布局和完整任务名称'; f.dispatch(search, 'input');
  assert.ok(byKey(p, 'member:task:fixture-0'), 'child search retains the renamed real parent');
  assert.ok(byKey(p, 'member:task:fixture-2'));
  search.value = ''; f.dispatch(search, 'input');

  p.openMember('task:fixture-0'); await settle();
  assert.ok(button(p, '第 2 轮 · 第二轮审查目标 · 已汇报'));
  const firstButton = button(p, '第 1 轮 · 首轮修复目标 · 已汇报');
  assert.ok(firstButton, 'history buttons retain each execution name');
  f.dispatch(firstButton, 'click'); await settle();
  assert.equal(p.selected, 'task:first');
  assert.equal(p.member.data.id, 'task:first');
  assert.equal(byKey(p, 'team-selection').querySelector('h2').textContent, '首轮修复目标');
  assert.match(byKey(p, 'team-selection').querySelector('.team-eyebrow').textContent, /Claude/);
  assert.equal(byKey(p, 'member:task:fixture-0').getAttribute('aria-selected'), 'true', 'old-round click preserves family selection');
  p.dispose();
});

test('refresh retains keyed rows, independent scroll, search IME, and updates selected details', async () => {
  const f = await teamFixture(), p = f.createPane(); await settle(); await settle();
  const row = byKey(p, 'member:task:fixture-0'), search = byKey(p, 'team-search'), outline = byKey(p, 'team-outline');
  const details = byKey(p, 'team-selection'); outline.scrollTop = 220; details.scrollTop = 120;
  f.dispatch(search, 'compositionstart'); search.value = '正在拼音';
  f.card.members = f.card.members.map((m) => ({ ...m, name: m.id === 'task:fixture-0' ? '更新后的任务名称' : m.name }));
  p.onAgents(new Set(['lead']));
  assert.equal(byKey(p, 'team-search'), search);
  assert.equal(search.value, '正在拼音');
  search.value = ''; f.dispatch(search, 'compositionend');
  assert.equal(byKey(p, 'member:task:fixture-0'), row, 'unchanged task rows retain identity');
  assert.match(row.textContent, /更新后的任务名称/);
  assert.equal(outline.scrollTop, 220); assert.equal(details.scrollTop, 120);
  assert.equal(byKey(p, 'team-search'), search);
  p.dispose();
});

test('disposed or foreign-scope reads cannot publish late artifacts or member data', async () => {
  const f = await teamFixture(), artifact = deferred(), member = deferred();
  f.state.artifacts = () => artifact.promise; f.state.member = () => member.promise;
  const p = f.createPane(); await settle();
  const before = p.detail, beforeMember = p.member;
  f.state.hostID = 'other'; artifact.resolve([{ path: 'foreign' }]); member.resolve(memberDetail(f.card.members[0]));
  await settle();
  assert.equal(p.detail, before); assert.equal(p.member, beforeMember);
  p.dispose();
});

test('a session failure cannot cancel the independent selected-member request', async () => {
  const f = await teamFixture(), member = deferred();
  f.state.agent = async () => { throw new Error('session unavailable'); };
  f.state.member = () => member.promise;
  const p = f.createPane(); await settle();
  member.resolve(memberDetail(f.card.members.at(-1))); await settle();
  assert.equal(p.member.data.id, p.selected);
  assert.match(byKey(p, 'team-selection').textContent, /完成授权范围内/);
  assert.ok(byKey(p, 'member:task:fixture-0'));
  p.dispose();
});

test('Lead reply keeps its live input and IME guard across workspace refreshes', async () => {
  const f = await teamFixture();
  Object.assign(f.card, { state: 'waiting', terminal: 'term', ask: { questionID: 'q1', agent: 'root', count: 1, text: '确认验收', options: ['允许', '拒绝'] } });
  const p = f.createPane(); await settle(); await settle(); p.back();
  const reply = p.askReply, input = reply.input;
  input.value = '中文回复'; input.selectionStart = 2; input.selectionEnd = 4;
  f.dispatch(input, 'input'); reply.ime.start();
  p.render();
  assert.equal(p.body.querySelector('.ask-reply'), input);
  assert.equal(p.askReply, reply); assert.equal(reply.ime.composing, true);
  assert.equal(input.value, '中文回复'); assert.equal(input.selectionStart, 2);
  f.dispatch(input, 'keydown', { key: 'Enter', keyCode: 229, isComposing: true });
  reply.ime.end();
  f.dispatch(input, 'keydown', { key: 'Enter' }); await settle();
  assert.equal(f.calls.filter((c) => c[0] === 'replyAgent').length, 0);
  assert.equal(p.body.querySelector('.ask-reply'), input);
  p.dispose();
});

test('manual names survive workspace rendering and hidden panes do not refetch', async () => {
  const f = await teamFixture(), p = f.createPane(); await settle(); await settle();
  f.card.title = '预览手动标题'; p.render();
  assert.match(byKey(p, 'team-lead').textContent, /预览手动标题/);
  p.back(); assert.match(byKey(p, 'team-selection').textContent, /Lead · 预览手动标题/);
  const reads = f.calls.length;
  p.el.offsetParent = null; p.onAgents(new Set(['lead']));
  assert.equal(f.calls.length, reads);
  assert.equal(p.needsRefresh, true);
  p.dispose();
});

test('shared pane keeps the ordinary nonleader member view and failure handling', async () => {
  const f = await teamFixture(); f.card.leader = false;
  f.state.agent = async () => ({ ...f.detail(), leader: false });
  const p = f.createPane({ memberId: 'task:fixture-0' }); await settle(); await settle();
  assert.equal(p.body.querySelector('.team-workspace'), null);
  assert.equal(p.member.data.id, 'task:fixture-0');
  assert.ok(button(p, '返回'));
  f.state.agent = async () => { throw new Error('ordinary failure'); };
  await p.load();
  assert.equal(p.detail, null); assert.equal(p.member.data, null);
  assert.match(p.body.textContent, /ordinary failure/);
  p.dispose();
});

test('deep lineage ancestor retention, component priority ordering, history label and ended edge cases', async () => {
  const members = [
    // Deep tree where root and mid are done (unmatched by search), while two leaf descendants match.
    { id: 'task:anc-root', parentId: 'root', name: '顶层历史根', cli: 'Codex', ended: '2026-11-10T00:00:00Z',
      task: { id: 'anc-root', state: 'done', outcome: 'reported_done', round: 1, rounds: 1, latest: 'anc-root', cli: 'Codex' } },
    { id: 'task:anc-mid', parentId: 'task:anc-root', name: '中间历史节点', cli: 'Codex', ended: '2026-11-10T00:01:00Z',
      task: { id: 'anc-mid', state: 'done', outcome: 'reported_done', round: 1, rounds: 1, latest: 'anc-mid', cli: 'Codex' } },
    { id: 'task:leaf-a', parentId: 'task:anc-mid', name: '深层命中A', cli: 'Codex', ended: '0001-01-01T00:00:00Z',
      task: { id: 'leaf-a', state: 'running', round: 1, rounds: 1, latest: 'leaf-a', cli: 'Codex' } },
    { id: 'task:leaf-b', parentId: 'task:anc-mid', name: '深层命中B', cli: 'Codex', ended: '',
      task: { id: 'leaf-b', state: 'running', round: 1, rounds: 1, latest: 'leaf-b', cli: 'Codex' } },
    // Unrelated root that must not be pulled into ancestors.
    { id: 'task:unrelated', parentId: 'root', name: '无关历史根', cli: 'Codex', ended: '2026-11-10T00:02:00Z',
      task: { id: 'unrelated', state: 'done', outcome: 'reported_done', round: 1, rounds: 1, latest: 'unrelated', cli: 'Codex' } },
    // Native active member with numeric ended=0 (Date.parse(0) > 0 => treated as ended).
    { id: 'native-zero', parentId: 'root', name: '数值零结束', status: 'active', cli: 'Claude', ended: 0 },
    // Waiting root to check component priority sorting (waiting before running before history).
    { id: 'task:wait-root', parentId: 'root', name: '等待人工根', cli: 'Claude', ended: null,
      task: { id: 'wait-root', state: 'running', round: 1, rounds: 1, latest: 'wait-root', cli: 'Claude', blockers: ['需要确认'] } },
  ];
  const f = await teamFixture({ members });
  const p = f.createPane({ teamLayout: 'list' });
  await settle(); await settle();

  // Waiting root sorts first, then the tree containing running leaves (with its history ancestors retained).
  const initialKeys = p.body.querySelectorAll('.team-task').map((el) => el.dataset.key);
  assert.deepEqual(initialKeys, [
    'team-lead', 'member:task:wait-root',
    'member:task:anc-root', 'member:task:anc-mid', 'member:task:leaf-a', 'member:task:leaf-b',
  ]);
  assert.equal(byKey(p, 'member:task:unrelated'), null, 'unrelated ended root stays folded');
  assert.equal(byKey(p, 'member:native-zero'), null, 'ended: 0 preserves Date.parse(0) > 0 ended parity');

  // Expand history: history label appears exactly once right before the pure-history components.
  f.dispatch(button(p, '展开已完成历史'), 'click');
  const labels = p.body.querySelectorAll('.team-outline-label').map((el) => el.textContent);
  assert.deepEqual(labels, ['当前任务', '历史任务']);
  const expandedKeys = p.body.querySelectorAll('.team-task').map((el) => el.dataset.key);
  assert.ok(expandedKeys.indexOf('member:task:unrelated') > expandedKeys.indexOf('member:task:leaf-b'));
  assert.ok(expandedKeys.includes('member:native-zero'));

  // Search for deep leaf text retains both ancestors and excludes unrelated root.
  const search = byKey(p, 'team-search');
  search.value = '深层命中';
  f.dispatch(search, 'input');
  assert.deepEqual(p.body.querySelectorAll('.team-task').map((el) => el.dataset.key), [
    'team-lead', 'member:task:anc-root', 'member:task:anc-mid', 'member:task:leaf-a', 'member:task:leaf-b',
  ]);
  search.value = '';
  f.dispatch(search, 'input');

  // Switch to board layout and verify single-pass lane bucketing places cards in the right lanes.
  f.dispatch(byKey(p, 'team-layout-board'), 'click');
  assert.equal(byKey(p, 'member:task:wait-root').dataset.lane, 'waiting');
  assert.equal(byKey(p, 'member:task:leaf-a').dataset.lane, 'running');
  assert.equal(byKey(p, 'member:task:unrelated').dataset.lane, 'reported');
  assert.equal(byKey(p, 'member:native-zero').dataset.lane, 'ended');
  p.dispose();
});
