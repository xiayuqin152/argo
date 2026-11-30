// Production pane/renderer/search with the existing inert host and DOM fixture.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';
import { teamFixture, memberDetail, settle, deferred } from '../team-workspace-fixture.mjs';

const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);
const count = p => byKey(p, 'team-match-count').textContent;
const search = (f, p, text) => { const input = byKey(p, 'team-search'); input.value = text; f.dispatch(input, 'input'); };
const filter = (f, p, value) => { const select = byKey(p, 'team-state-filter'); select.value = value; f.dispatch(select, 'change'); };
const row = (p, id) => byKey(p, 'member:task:' + id);
const task = (id, fields = {}) => ({
  id: 'task:' + id, name: 'worker-' + id, parentId: 'root', cli: 'Codex', status: 'active',
  task: { id, taskID: id, latest: id, round: 1, rounds: 1, cli: 'Codex', model: 'gpt-6-astra', state: 'running', outcome: 'running', ...fields },
});
function roster() {
  const question = task('decision', { state: 'done', outcome: 'blocked', question: { question: { text: 'regional-permission，确认区域权限' } } });
  question.parentId = 'task:busy-0';
  return [...Array.from({ length: 22 }, (_, i) => task('busy-' + i)), question,
    task('dependency', { state: 'done', outcome: 'blocked', model: 'gpt-6.1-sol', blockers: ['release-window-approval，确认发布窗口'] }),
    task('no-body', { state: 'done', outcome: 'blocked' })];
}
function publish(f, members) {
  const before = { ...f.card };
  f.card.members = members;
  // The same assertions also exercise 698's actual publication boundary.
  f.memberSnapshots?.prepareAgentMembers([f.card], [before]);
  if (f.memberSnapshots) assert.ok(Object.isFrozen(f.card.members));
}
async function ready(t, layout = 'list', members = roster()) {
  const f = await teamFixture({ members, agentsSource: process.env.ARGO_TEAM_AGENTS_SOURCE });
  publish(f, members);
  f.state.member = async id => ({ ...memberDetail(f.card.members.find(m => m.id === id)), usage: {} });
  const scrolls = [], scroll = f.Element.prototype.scrollIntoView;
  f.Element.prototype.scrollIntoView = function (options) {
    if (this.dataset.key === 'team-member-ask') scrolls.push({ id: this.dataset.member, text: this.textContent });
    scroll.call(this, options);
  };
  const p = f.createPane({ teamLayout: layout, memberId: members[0].id });
  t.after(() => p.dispose()); await settle(); await settle();
  return { f, p, scrolls };
}

for (const layout of ['list', 'board']) {
  test(`${layout}: 25 members find question/blocker bodies and open the exact execution once`, async t => {
    const { f, p, scrolls } = await ready(t, layout), before = JSON.stringify(f.card.members), calls = f.calls.length;
    assert.equal(f.card.members.length, 25);
    filter(f, p, 'blocked');
    for (const [needle, id] of [['regional-permission', 'decision'], ['release-window-approval', 'dependency']]) {
      search(f, p, needle);
      assert.equal(count(p), '匹配 1 个任务');
      assert.equal(row(p, id).querySelector('.team-task-match').textContent, '问题/阻塞正文命中');
      assert.match(row(p, id).getAttribute('aria-label'), /问题\/阻塞正文命中/);
      const rows = f.workspace.teamMemberRows(f.card.members, 'lead', needle);
      assert.deepEqual(Array.from(rows, r => r.member.id), ['task:' + id]);
      assert.equal(rows[0].askMatch, '问题/阻塞正文命中');
    }
    assert.equal(f.calls.length, calls, 'searching never reads APIs or sends acknowledgements/replies');
    assert.equal(JSON.stringify(f.card.members), before);
    search(f, p, 'regional-permission');
    if (layout === 'list') assert.match(row(p, 'busy-0').getAttribute('aria-label'), /父级路径，不计入匹配/);
    f.dispatch(row(p, 'decision'), 'click'); await settle(); await settle();
    assert.equal(p.selected, 'task:decision'); assert.equal(p.member.data.id, 'task:decision');
    assert.deepEqual(scrolls, [{ id: 'task:decision', text: '最近动作regional-permission，确认区域权限' }]);
    assert.deepEqual(f.calls.slice(calls).map(c => c[0]), ['member'], 'opening uses the existing one member read only');
    assert.deepEqual(f.calls.at(-1).slice(0, 4), ['member', 'fixture', 'lead', 'task:decision']);
    byKey(p, 'team-selection').scrollTop = 180;
    p.renderSummary(); await p.loadMember('task:decision');
    assert.equal(scrolls.length, 1, 'passive renders and detail refresh never repeat search navigation');
    assert.equal(JSON.stringify(f.card.members), before, 'opening never mutates worker records');
    search(f, p, 'release-window-approval'); f.dispatch(row(p, 'dependency'), 'click'); await settle();
    assert.equal(p.member.data.task.id, 'dependency');
    assert.deepEqual(scrolls[1], { id: 'task:dependency', text: '最近动作release-window-approval，确认发布窗口' });
  });

  test(`${layout}: body search retains state/model intersections and native IME/keyboard controls`, async t => {
    const { f, p, scrolls } = await ready(t, layout);
    filter(f, p, 'blocked'); search(f, p, 'gpt-6.1-sol');
    assert.equal(count(p), '匹配 1 个任务'); assert.ok(row(p, 'dependency'));
    assert.equal(row(p, 'dependency').querySelector('.team-task-match'), null, 'model-only hit is not a body hit');
    if (layout === 'list') {
      const select = byKey(p, 'team-view-mode'); select.value = 'model'; f.dispatch(select, 'change');
    }
    search(f, p, 'regional-permission');
    assert.equal(count(p), '匹配 1 个任务');
    if (layout === 'list') assert.match(p.body.querySelector('.team-model-group').textContent, /6-astra ×1/);
    filter(f, p, 'active'); assert.equal(count(p), '匹配 0 个任务');
    filter(f, p, 'waiting'); assert.equal(count(p), '匹配 1 个任务');
    search(f, p, '');
    const input = byKey(p, 'team-search'), before = count(p), selected = p.selected, calls = f.calls.length;
    input.focus(); f.dispatch(input, 'compositionstart'); search(f, p, '区域');
    assert.equal(count(p), before, 'composition does not replace the focused search/results');
    input.value = '区域权限'; f.dispatch(input, 'compositionend');
    assert.equal(count(p), '匹配 1 个任务'); assert.equal(byKey(p, 'team-search'), input);
    assert.equal(f.context.document.activeElement, input); assert.equal(input._on.keydown, undefined);
    const hit = row(p, 'decision'); hit.focus();
    f.dispatch(hit, 'keydown', { key: 'Enter', isComposing: true });
    assert.equal(p.selected, selected); assert.equal(f.calls.length, calls);
    f.dispatch(hit, 'keydown', { key: 'Enter' }); await settle(); await settle();
    assert.equal(p.selected, 'task:decision'); assert.equal(scrolls.length, 1);
    assert.equal(f.context.document.activeElement, row(p, 'decision'), 'roving row focus remains available');
    assert.equal(f.calls.length, calls + 1);
  });
}

test('rows/list/board omit old-round body hits, including a retained subset missing its latest execution', async t => {
  const current = task('new', { taskID: 'family', round: 2, rounds: 2, question: { question: { text: 'current-only' } } });
  const old = task('old', { taskID: 'family', latest: 'new', rounds: 2, question: { question: { text: 'stale-only' } } });
  const orphan = task('retained-old', { latest: 'not-retained', question: { question: { text: 'orphan-only' } } });
  const { f, p } = await ready(t, 'list', [old, current, orphan]);
  for (const layout of ['list', 'board']) {
    p.teamLayout = layout;
    for (const needle of ['stale-only', 'orphan-only']) {
      search(f, p, needle); assert.equal(count(p), '匹配 0 个任务');
      assert.equal(f.workspace.teamMemberRows(f.card.members, 'lead', needle).length, 0);
    }
    search(f, p, 'current-only'); assert.equal(count(p), '匹配 1 个任务'); assert.ok(row(p, 'new'));
  }
  const exact = f.workspace.teamMemberRows(f.card.members, 'lead', 'task:old');
  assert.equal(exact[0].historical, true); assert.equal(exact[0].executionID, 'old');
  assert.equal(exact[0].askMatch, undefined, 'explicit old-ID lookup keeps its historical semantics');
});

test('only provided question text is searched; taskAsk keeps report fallback and question precedence', async t => {
  const members = [
    task('missing'), task('empty', { question: { question: { text: '' } } }),
    task('invalid', { question: { question: { text: true } } }),
    { id: 'native-bool', name: 'native flag', status: 'waiting', ask: true },
    { id: 'native-text', name: 'native text', status: 'waiting', ask: { text: 'native-body' } },
    task('report', { report: { status: 'blocked', summary: 'report-fallback' } }),
    task('report-blockers', { report: { status: 'blocked', blockers: ['report-blocker'] } }),
    task('precedence', { question: { question: { text: 'current-question' } }, blockers: ['secondary-blocker'] }),
  ];
  const { f, p, scrolls } = await ready(t, 'board', members);
  for (const needle of ['true', 'undefined', '[object Object]', 'secondary-blocker']) {
    search(f, p, needle); assert.equal(count(p), '匹配 0 个任务');
    assert.equal(f.workspace.teamMemberRows(members, 'lead', needle).length, 0);
  }
  for (const needle of ['native-body', 'report-fallback', 'report-blocker', 'current-question']) {
    search(f, p, needle); assert.equal(count(p), '匹配 1 个任务');
    assert.equal(f.workspace.teamMemberRows(members, 'lead', needle).length, 1);
  }
  search(f, p, 'native-body'); f.dispatch(byKey(p, 'member:native-text'), 'click'); await settle();
  assert.equal(p.selected, 'native-text'); assert.equal(scrolls[0].id, 'native-text');
});

test('a new summary wins over stale member/Lead bodies and a consumed missing target never scrolls later', async t => {
  const { f, p, scrolls } = await ready(t), wait = deferred();
  const old = f.card.members.find(m => m.task.id === 'decision');
  f.state.member = () => wait.promise;
  p.openMember(old.id); await settle();
  publish(f, f.card.members.map(m => m.id === old.id ? { ...m, task: { ...m.task, question: { question: { text: 'new-body' } } } } : m));
  p.onAgents(new Set(['lead'])); search(f, p, 'regional-permission');
  assert.equal(count(p), '匹配 0 个任务');
  wait.resolve({ ...memberDetail(old), usage: {} }); await settle(); await settle();
  assert.equal(count(p), '匹配 0 个任务'); assert.match(p.member.data.task.question.question.text, /regional-permission/);
  search(f, p, 'new-body'); assert.equal(count(p), '匹配 1 个任务');
  assert.equal(byKey(p, 'team-member-ask').textContent, '最近动作new-body');
  p.noteMemberOpen(old.id, { askQuery: 'regional-permission' }); p.renderSummary();
  assert.equal(scrolls.length, 0); assert.equal(p.memberOpenIntent.askQuery, undefined);
  publish(f, f.card.members.map(m => m.id === old.id ? old : m)); p.renderSummary();
  assert.equal(scrolls.length, 0, 'a later matching body cannot revive expired navigation');
});

test('workspace search provider carries the body reason and exact-member intent, and rejects a stale family row', async t => {
  const { f, p, scrolls } = await ready(t);
  const source = await readFile(new URL('../../js/main.js', import.meta.url), 'utf8');
  const start = source.indexOf('// Workers of the current workspace'), end = source.indexOf('sidebar.initSidebar(', start);
  assert.ok(start >= 0 && end > start);
  let provider;
  vm.runInNewContext(source.slice(start, end), {
    addContextProvider: fn => { provider = fn; }, app: f.app, activeHostID: () => 'fixture',
    ...f.workspace, beginNavigation: f.navigation.beginNavigation, agents: f.agents,
  });
  const rows = provider({ q: 'regional-permission', checkTarget: () => () => '' });
  assert.equal(rows.length, 1); assert.equal(rows[0].check(), ''); assert.match(rows[0].aria, /问题\/阻塞正文命中/);
  const calls = f.calls.length;
  assert.equal(rows[0].run(), true); await settle(); await settle();
  assert.equal(p.selected, 'task:decision'); assert.equal(scrolls.length, 1);
  assert.deepEqual(f.calls.slice(calls).map(c => c[0]), ['member'], 'real openDrawer reuses the existing pane without addPane or reply');
  publish(f, f.card.members.filter(m => m.task.id !== 'decision'));
  assert.equal(rows[0].check(), '成员已变化，请重新搜索');
});

test('frozen mainline board body hits invalidate cached children while retaining deduplicated status', async t => {
  const member = task('partial', { state: 'done', outcome: 'partial', reportError: 'worker 部分完成',
    question: { question: { text: 'regional-permission' } } });
  const { f, p } = await ready(t, 'board', [member]);
  const snapshot = f.card.members, counts = f.memberSnapshots.workerCounts(f.card), calls = f.calls.length;
  const card = row(p, 'partial');
  const check = hit => {
    assert.equal(row(p, 'partial'), card, 'query changes retain the exact execution card');
    assert.equal(card.querySelector('.team-task-match')?.textContent || '', hit ? '问题/阻塞正文命中' : '');
    for (const text of [card.textContent, card.getAttribute('aria-label')]) {
      assert.equal(text.split('worker 部分完成').length - 1, 1, 'status remains deduplicated');
      assert.equal(text.includes('问题/阻塞正文命中'), hit);
    }
    assert.equal(card.querySelector('.team-worker-name').parentElement, card);
  };
  search(f, p, 'gpt-6-astra'); check(false);
  search(f, p, 'regional-permission'); check(true);
  const name = card.querySelector('.team-worker-name'), match = card.querySelector('.team-task-match');
  publish(f, structuredClone(snapshot)); p.renderSummary();
  assert.equal(f.card.members, snapshot);
  assert.equal(f.memberSnapshots.workerCounts(f.card), counts);
  assert.equal(card.querySelector('.team-worker-name'), name);
  assert.equal(card.querySelector('.team-task-match'), match);
  check(true);
  search(f, p, 'gpt-6-astra'); check(false);
  search(f, p, 'regional-permission'); check(true);
  assert.equal(f.calls.length, calls, 'cache and query transitions do not read member data');
});
