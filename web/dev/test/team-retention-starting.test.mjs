import test from 'node:test';
import assert from 'node:assert/strict';
import { delegateCoverage, isOngoing, sessionDelegates } from '../../js/agent-chat-delegation-model.js';
import { workerCounts } from '../../js/lead-badge-model.js';

const coverage = { total: 137, retained: 134, omittedHistory: 261 };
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

test('400 executions retain blocked reports for the lead without counting them as running jobs', () => {
  const { all, retained } = roster();
  assert.equal(all.length, 400); assert.equal(retained.length, 136);
  const card = { run: 'lead', members: retained, memberRetention: coverage };
  assert.equal(delegateCoverage(coverage), '任务摘要保留 134/137 项，已省略 261 个历史轮次');
  assert.equal(delegateCoverage({ total: 2, retained: 2, omittedHistory: 0 }), '');
  assert.equal(delegateCoverage(), '');
  for (const [state, outcome, running, starting, queued, waiting] of [
    ['starting', 'running', 1, 2, 1, 1], ['running', 'running', 2, 1, 1, 1], ['queued', 'running', 1, 1, 2, 1],
    ['done', 'blocked', 1, 1, 1, 2], ['done', 'reported_done', 1, 1, 1, 1],
  ]) {
    const m = retained.find((m) => m.task.id === 'phase-new');
    m.task.state = state; m.task.outcome = outcome;
    m.task.question = outcome === 'blocked' ? { question: { text: '内部问题' } } : null;
    const rows = sessionDelegates(card, []);
    assert.deepEqual(workerCounts(card), { running, starting, queued, waiting });
    assert.equal(rows.length, coverage.retained);
    assert.equal(rows.filter(isOngoing).length, running + starting + queued);
    assert.equal(rows.filter(row => row.tone === 'blocked').length, waiting);
    assert.equal(rows.filter(row => row.tone === 'waiting').length, 0);
    assert.equal(rows.filter(row => row.tone === 'starting').length, starting);
    assert.equal(rows.filter(row => row.tone === 'queued').length, queued);
    assert.ok(!rows.some(row => row.id.endsWith('-old')));
    assert.ok(!JSON.stringify(rows).includes('内部问题'));
  }
});

test('a blocked, finished task with no question stays out of ongoing work', () => {
  const members = [{ id: 'task:blocked', task: { id: 'blocked', outcome: 'blocked', state: 'done' } }];
  const [row] = sessionDelegates({ run: 'lead', members }, []);
  assert.equal(row.state, '受阻');
  assert.equal(isOngoing(row), false);
});

test('the actual model is preferred to the requested model and command name', () => {
  const rows = sessionDelegates({ run: 'lead', members: [
    { id: 'member-a', usage: { model: 'actual' }, model: 'declared', cli: 'Codex', status: 'active' },
    { id: 'task:worker', usage: { model: 'fallback' }, task: { id: 'worker', model: 'requested', state: 'running', cli: 'Codex' } },
  ] }, []);
  assert.deepEqual(rows.map(row => row.model), ['actual', 'fallback']);
});
