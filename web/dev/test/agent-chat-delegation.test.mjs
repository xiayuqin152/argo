import test from 'node:test';
import assert from 'node:assert/strict';
import { delegationThreads, projectDelegations, sessionDelegates, scopedTaskRows, taskRoundRows, delegationProgress, isOngoing, delegateBatches } from '../../js/agent-chat-delegation-model.js';
import { projectChat, toolPresentation } from '../../js/agent-chat-tools-model.js';

const run = 'lead';
const dispatch = (name, args, fields = {}) => toolPresentation({ type: 'tool', name, text: JSON.stringify(args), ...fields });
const spawn = (id, task_name = 'check') => dispatch('collaboration.spawn_agent', { message: 'inspect', task_name },
  id ? { output: JSON.stringify({ agent_id: id }) } : {});
test('native dispatches and scripted tasks stay below the final answer across a compaction', () => {
  const at = '2026-12-17T01:00:00Z';
  const first = { id: 'dispatch', type: 'tool', name: 'spawn_agent', call: 'agent', text: '{"message":"check"}' };
  const start = [{ id: 'user', type: 'message', role: 'user', text: 'verify', at }, first];
  const before = projectChat(start);
  const after = projectChat([...start,
    { id: 'compact', type: 'event', name: 'compact', text: 'compact' },
    { id: 'mid', type: 'message', role: 'assistant', phase: 'commentary', text: 'checking' },
    { id: 'follow', type: 'tool', name: 'followup_task', call: 'again', text: '{"target":"a","message":"verify"}' },
    { id: 'compact2', type: 'event', name: 'compact', text: 'compact' },
    { id: 'final', type: 'message', role: 'assistant', text: 'done' },
    { id: 'next', type: 'message', role: 'user', at: '2026-12-17T02:00:00Z', text: 'next' },
    { id: 'later', type: 'message', role: 'assistant', text: 'second' },
  ], before);
  const replies = after.groups.filter(g => g.kind === 'assistant');
  const final = replies.find(g => g.children.some(c => c.id === 'final'));
  const rows = [{ id: 'script', created: at, tone: 'active' }];
  assert.deepEqual([...delegateBatches(rows, new Set(), after.groups)], [[final.id, rows]]);
  assert.deepEqual(replies.map(g => g.children.filter(c => c.delegate).map(c => c.id)), [[], ['dispatch', 'follow'], []]);
  assert.equal(before.groups.at(-1).children[0].id, 'dispatch');
  assert.equal(after.tools.get(first).view, before.tools.get(first).view);
});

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
  assert.equal(after.reply, '');
  assert.equal(after.prompt, 'test again');
});

test('one worker counts once per answer while retaining every receipt and unbound launch', () => {
  const first = spawn(exec), second = command('argo task start job');
  const follow = dispatch('followup_task', { target: exec, message: 'retry' }, { output: '{}' });
  const next = command(`argo task send ${exec} again`);
  const calls = [first, second, spawn(), follow, next, spawn()].map((call, id) => ({ ...call, id: 'call-' + id }));
  const groups = delegationThreads(calls);
  assert.deepEqual(groups.map(g => g.id), ['call-0', 'call-1', 'call-2', 'call-5']);
  assert.deepEqual(groups.map(g => g.children), [[calls[0], calls[3]], [calls[1], calls[4]], [calls[2]], [calls[5]]]);
  const member = { id: exec, status: 'complete' };
  const details = projectDelegations(groups.map(g => g.children.at(-1)), { run, members: [member] },
    [{ id: exec, run, state: 'failed' }], run);
  assert.deepEqual(details.map(row => row.tone), ['done', 'error', 'starting', 'starting']);
  const [old, live] = projectDelegations([first, follow], { run, members: [member] }, [], run);
  assert.equal(old.tone, 'sent');
  assert.equal(live.tone, 'done');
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
  assert.deepEqual(delegationProgress(rows), { active: 2, since: started, total: 3, done: 0, failed: 0, blocked: 0, stopped: 1 });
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
  assert.deepEqual(delegationProgress([...manual, { tone: 'starting' }]), { active: 1, since: '', total: 4, failed: 1, done: 1, blocked: 0, stopped: 0 });
});

test('batch workers use visible prompt boundaries and never duplicate a dispatch receipt', () => {
  const groups = [
    { kind: 'user', at: '2026-12-16T01:00:00Z' }, { kind: 'assistant', id: 'before' },
    { kind: 'user', at: '2026-12-16T02:00:00Z' }, { kind: 'assistant', id: 'now' },
  ];
  const rows = sessionDelegates({ run, members: [
    { id: 'other', name: 'before', started: '2026-12-16T01:30:00Z', status: 'active' },
    { id: 'first', name: 'one', started: '2026-12-16T02:00:00Z', status: 'active' },
    { id: 'orphan', name: 'unknown', status: 'active' },
    { id: 'old', name: 'prior', status: 'complete' },
  ] }, [
    { run: 'another', id: 'independent', state: 'running' },
    { run, id: 'first', name: 'two', state: 'running', created: '2026-12-16T02:00:00Z' },
    { run, id: 'second', name: 'three', state: 'done', created: '2026-12-16T02:10:00Z' },
  ]);
  const batches = delegateBatches(rows, new Set(['native:first', 'task:second']), groups);
  assert.deepEqual(batches.get('before').map(r => r.id), ['native:other']);
  assert.deepEqual(batches.get('now').map(r => r.id), ['task:first']);
  assert.deepEqual(batches.get('').map(r => r.id), ['native:orphan']);
  assert.deepEqual([...delegateBatches(rows, new Set(), []).values()].flat().map(r => r.id).sort(),
    ['native:first', 'native:orphan', 'native:other', 'task:first']);
});

test('dispatch time owns queued work and an undated prompt cannot transfer its rows to the previous turn', () => {
  const before = '2026-12-16T02:00:00Z', after = '2026-12-16T03:00:00Z';
  const rows = sessionDelegates({ run }, [
    { id: 'late', run, state: 'running', created: before, started: after, progress: 'checking files' },
    { id: 'blocked', run, state: 'done', created: before, outcome: 'blocked', ask: 'internal', progress: 'old' },
  ]);
  const a = [{ kind: 'user', at: before }, { kind: 'assistant', id: 'a' }];
  const b = [{ kind: 'user', at: after }, { kind: 'assistant', id: 'b' }];
  assert.equal(rows[0].preview, 'checking files');
  assert.equal(rows[1].state, '受阻');
  assert.doesNotMatch(JSON.stringify(rows), /internal|old/);
  const batches = groups => delegateBatches(rows, new Set(), groups);
  assert.deepEqual([...batches([...a, ...b])], [['a', rows]]);
  const queued = sessionDelegates({ run, members: [{ name: 'pending', started: '0001-01-01T00:00:00Z',
    task: { id: 'q', created: before, state: 'queued' } }] }, []);
  assert.equal(queued[0].created, before);
  assert.equal(delegationProgress(queued).since, '');
  assert.deepEqual([...delegateBatches(queued, new Set(), [...a, ...b])], [['a', queued]]);
  assert.deepEqual([...batches([...a, { kind: 'user' }, ...b])], [['', [rows[0]]]]);
  assert.deepEqual(delegationProgress(rows), { active: 1, since: after, total: 2, failed: 0, done: 0, blocked: 1, stopped: 0 });
});

test('live question text cannot become the activity preview or a detail reply', () => {
  const task = { id: exec, run, state: 'done', outcome: 'blocked', ask: 'internal question', summary: 'internal report' };
  const card = { run, members: [{ id: 'a', status: 'active', ask: true, activity: 'internal' }] };
  const projected = projectDelegations([spawn('a'), command('argo-cli task start --name check hello')], card, [task], run);
  assert.deepEqual(projected.map(r => [r.tone, r.preview, r.reply]), [['waiting', '', ''], ['blocked', '', '']]);
  assert.doesNotMatch(JSON.stringify(sessionDelegates(card, [task])), /internal/);
});

test('only the requested session can provide a previous run, even if an old service ignored the filter', () => {
  const rows = [{ id: 'new', run }, { id: 'old', run: 'before' }, { id: 'unowned' }];
  assert.deepEqual(scopedTaskRows({ rows }, run), rows.slice(0, 1));
  assert.deepEqual(scopedTaskRows({ rows, scopeRun: run }, run), rows);
  assert.deepEqual(scopedTaskRows({ rows, scopeRun: 'another' }, run), []);
  assert.deepEqual(scopedTaskRows({ rows }, ''), []);
});

test('search keeps the matching historical execution alongside the live family head', () => {
  const old = { id: 'one', taskID: 'one', round: 1, rounds: 2, created: '2026-12-10T09:00:00Z', run: 'earlier',
    name: 'original check', state: 'done', outcome: 'reported_done', summary: 'exact match' };
  const latest = { ...old, id: 'two', name: 'second check', round: 2, created: '2026-12-10T09:05:00Z', run,
    state: 'running', outcome: '', progress: 'compiling' };
  assert.deepEqual(sessionDelegates({ run }, [latest], [old]).map(t => t.id), ['task:two']);
  const matches = sessionDelegates({ run }, [latest], [old, old, latest], true);
  assert.deepEqual(matches.map(t => [t.id, t.round, t.preview]), [['task:two', 2, 'compiling'], ['task:one', 1, 'exact match']]);
  assert.equal(matches[1].family, 'one');
  const blocked = { ...old, outcome: 'blocked', summary: 'private question' };
  assert.doesNotMatch(JSON.stringify(sessionDelegates({ run }, [latest], [blocked], true)), /private question/);
});

test('prior rounds keep their timestamps, exclude other runs and never show worker questions', () => {
  const active = { id: 'a', run, round: 3, state: 'running', created: '2026-12-10T10:00:00Z' };
  const stale = { ...active, run: 'elsewhere', progress: 'another run' };
  const done = { ...active, id: 'b', round: 2, state: 'done', outcome: 'reported_done', summary: 'complete', finished: '2026-12-10T10:05:00Z' };
  const blocked = { ...done, id: 'c', round: 1, outcome: 'blocked', summary: 'worker question' };
  const rows = taskRoundRows([active, done, blocked], [stale, { ...done, state: 'running' }]);
  assert.deepEqual(rows.map(t => t.tone), ['active', 'done', 'blocked']);
  assert.equal(rows[1].ended, done.finished);
  assert.equal(rows[1].preview, 'complete');
  assert.doesNotMatch(JSON.stringify(rows), /another run|worker question/);
  const waiting = taskRoundRows([active], [{ ...active, ask: 'question', progress: 'question' }]);
  assert.equal(waiting[0].tone, 'waiting');
  assert.equal(waiting[0].preview, '');
});
