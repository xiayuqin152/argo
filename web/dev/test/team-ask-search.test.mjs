// Production pane/renderer/search with the existing inert host and DOM fixture.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';
import { teamFixture, memberDetail, settle } from '../team-workspace-fixture.mjs';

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
async function ready(t, members = roster()) {
  const f = await teamFixture({ members });
  publish(f, members);
  f.state.member = async id => memberDetail(f.card.members.find(m => m.id === id));
  const p = f.createPane(); t.after(() => p.dispose()); await settle();
  return { f, p };
}

test('member search reads only the latest family and allows an exact earlier round lookup', async t => {
  const current = task('new', { taskID: 'family', round: 2, rounds: 2, question: { question: { text: 'current-only' } } });
  const old = task('old', { taskID: 'family', latest: 'new', rounds: 2, question: { question: { text: 'stale-only' } } });
  const orphan = task('retained-old', { latest: 'not-retained', question: { question: { text: 'orphan-only' } } });
  const { f } = await ready(t, [old, current, orphan]);
  const rows = q => f.workspace.teamMemberRows(f.card.members, 'lead', q);
  assert.equal(rows('stale-only').length, 0);
  assert.equal(rows('orphan-only').length, 0);
  assert.equal(rows('current-only')[0].member.id, current.id);
  assert.equal(rows('task:old')[0].member.id, old.id);
  assert.equal(rows('task:old')[0].historical, true);
  assert.equal(rows('task:missing').length, 0);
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
  const { f } = await ready(t, members);
  for (const needle of ['true', 'undefined', '[object Object]', 'secondary-blocker']) {
    assert.equal(f.workspace.teamMemberRows(members, 'lead', needle).length, 0);
  }
  for (const needle of ['native-body', 'report-fallback', 'report-blocker', 'current-question']) {
    assert.equal(f.workspace.teamMemberRows(members, 'lead', needle).length, 1);
  }
});

test('workspace search provider carries the body reason and exact-member intent, and rejects a stale family row', async t => {
  const { f, p } = await ready(t);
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
  assert.equal(p.selected, 'task:decision');
  assert.deepEqual(f.calls.slice(calls).map(c => c[0]), ['member'], 'real openDrawer reuses the existing pane without addPane or reply');
  publish(f, f.card.members.filter(m => m.task.id !== 'decision'));
  assert.equal(rows[0].check(), '成员已变化，请重新搜索');
});
