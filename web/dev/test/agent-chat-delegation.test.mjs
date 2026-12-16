import test from 'node:test';
import assert from 'node:assert/strict';
import { projectDelegations, sessionDelegates, delegationProgress, isOngoing } from '../../js/agent-chat-delegation-model.js';
import { toolPresentation } from '../../js/agent-chat-tools-model.js';

const run = 'lead';
const dispatch = (name, args, fields = {}) => toolPresentation({ type: 'tool', name, text: JSON.stringify(args), ...fields });
const spawn = (id, task_name = 'check') => dispatch('collaboration.spawn_agent', { message: 'inspect', task_name },
  id ? { output: JSON.stringify({ agent_id: id }) } : {});
const exec = 't1201-123456-1122abcd';
const receipt = `${exec}\n已在后台启动「检查」 · argo task wait ${exec}`;
const command = cmd => dispatch('exec_command', { cmd }, { output: receipt });

test('a matching name never substitutes for a native ID, including while the receipt streams in', () => {
  const card = { run, members: [
    { id: 'a', name: 'check', status: 'active', activity: 'one' },
    { id: 'b', name: 'check', status: 'complete', activity: 'two' },
  ] };
  const pending = spawn();
  const [first, next] = projectDelegations([pending, spawn('b')], card, [], run);
  assert.equal(first.tone, 'starting');
  assert.equal(first.id, '');
  assert.equal(first.reply, '');
  assert.equal(next.reply, 'two');
  const [received] = projectDelegations([spawn('a')], card, [], run);
  assert.equal(received.reply, 'one');
  assert.equal(received.tone, 'active');
  for (const other of ['', 'other']) {
    const [lost] = projectDelegations([spawn('b')], card, [], other);
    assert.equal(lost.id, '');
    assert.equal(lost.reply, '');
  }
});

test('only the newest follow-up reflects live status, including an internal question', () => {
  const card = { run, members: [{ id: 'a', status: 'waiting', activity: 'pending' }] };
  const next = dispatch('followup_task', { target: 'a', message: 'test again' }, { output: '{}' });
  const [before, after] = projectDelegations([spawn('a'), next], card, [], run);
  assert.equal(before.tone, 'sent');
  assert.equal(before.id, '');
  assert.equal(after.id, 'a');
  assert.equal(after.state, '等待主会话');
  assert.equal(after.prompt, 'test again');
});

test('Argo task receipts require the matching command and exact execution in this run', () => {
  const call = command('argo-cli task start --name check hello');
  assert.equal(call.delegate.task, exec);
  assert.equal(command(`argo task send ${exec} hello`).delegate.task, exec);
  assert.equal(command('echo argo task start').delegate, undefined);
  assert.equal(dispatch('exec_command', { cmd: 'argo task start hello' }, { output: receipt + '!', exit: 1 }).delegate, undefined);
  const task = { id: exec, taskID: 'rounds', run, name: 'check', summary: 'reply', state: 'done', outcome: 'reported_done', created: '2026-12-01T12:35:01Z' };
  const other = { ...task, run: 'another', summary: 'wrong owner' };
  const card = { run, members: [{ id: exec, status: 'complete', activity: 'native' }] };
  const [ar, native] = projectDelegations([call, spawn(exec)], card, [other, task], run);
  assert.equal(ar.id, `task:${exec}`);
  assert.equal(ar.reply, 'reply');
  assert.equal(native.id, exec);
  assert.equal(native.reply, 'native');
  const latest = { ...task, id: 'second', created: '2026-12-01T12:39:00Z' };
  for (const list of [[other], [task, latest], [latest, task]]) {
    const [old] = projectDelegations([call], card, list, run);
    assert.equal(old.id, '');
    assert.equal(old.reply, '');
  }
});

test('a synchronous Task result is displayed once, without the resume annotation', () => {
  const task = dispatch('Task', { prompt: 'calculate', description: 'check' },
    { childID: 'same', output: 'finished\nagentId: same (for resuming this worker)' });
  const [projected] = projectDelegations([task], { run, members: [{ id: 'same', status: 'complete', activity: 'duplicate' }] }, [], run);
  assert.equal(projected.reply, 'finished');
  assert.equal(projected.prompt, 'calculate');
  assert.equal(projected.state, '已完成');
  assert.equal(dispatch('mcp__remote__task', { prompt: 'calculate' }).delegate, undefined);
});

test('a failed dispatch does not show the raw receipt or bind another worker', () => {
  const failed = dispatch('spawn_agent', { message: 'calculate' },
    { failed: true, output: '{"agent_id":"old","error":{"message":"worker unavailable","detail":"raw fields"}}' });
  const [projected] = projectDelegations([failed], { run, members: [{ id: 'old', status: 'active' }] }, [], run);
  assert.equal(projected.id, '');
  assert.equal(projected.tone, 'error');
  assert.equal(projected.reply, 'worker unavailable');
});

test('the session list includes one row per task family, scoped to this run', () => {
  const started = '2026-12-16T01:02:03Z';
  const member = { id: 'native', name: 'read', status: 'active', workflow: 'review', phase: '检查', started };
  const card = { run, members: [
    member, { id: 'task:first', task: { taskID: 'family', id: 'first', latest: 'next', state: 'running' } },
    { id: 'task:next', name: 'compile', started, task: { taskID: 'family', id: 'next', latest: 'next', state: 'running' } },
    { id: 'task:third', task: { id: 'third', state: 'done', outcome: 'cancelled' } },
  ] };
  const old = { run, id: 'first', taskID: 'family', name: 'old batch', state: 'running', created: '2026-12-16T01:02:01Z' };
  const rows = sessionDelegates(card, [old, { ...old, id: 'next', created: started, name: 'compile' },
    { ...old, id: 'other', run: 'other', created: '2026-12-16T03:01:00Z' }, { id: 'solo' }]);
  assert.deepEqual(rows.map(r => r.id), ['native:native', 'task:next', 'task:third']);
  assert.equal(rows[0].phase, '检查');
  assert.equal(rows[2].state, '已停止');
  assert.deepEqual(delegationProgress(rows), { active: 2, since: started, total: 3, done: 0, failed: 0 });
  assert.deepEqual(sessionDelegates(null, [old]), []);
  assert.deepEqual(sessionDelegates({ members: [member] }, [old]), rows.slice(0, 1));
});

test('active totals exclude old receipts, failed calls and incomplete timestamps', () => {
  const manual = sessionDelegates({ members: [
    { id: 'n', status: 'waiting', ask: 'internal question', started: '0001-01-01T00:00:00Z' },
    { id: 'x', status: 'failed' },
    { id: 'y', status: 'complete' },
  ] }, []);
  assert.equal(manual[0].state, '等待主会话');
  assert.doesNotMatch(JSON.stringify(manual), /internal question/);
  assert.equal(manual.filter(isOngoing).length, 1);
  assert.deepEqual(delegationProgress([...manual, { tone: 'starting' }]), { active: 1, since: '', total: 4, failed: 1, done: 1 });
});
