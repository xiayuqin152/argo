// FT44-04 「给自己留一句」: storage shape, one-line cleaning, retirement and the
// review's use of the notes.
import test from 'node:test';
import assert from 'node:assert/strict';
import { NOTES_KEY, NOTE_MAX, emptyNotes, parseNotes, cleanNote, agentNote, taskNote, setAgentNote, setTaskNote, pruneAgents, pruneTasks, noteList } from '../../js/self-notes-model.js';
import { unfinishedCount, notedRows } from '../../js/digest-model.js';
import { mirroredKey } from '../../js/page-state.js';

test('notes are page user state mirrored to the Mac shell (D68)', () => {
  assert.equal(mirroredKey(NOTES_KEY), true);
});

test('a stored value: absent is empty, a newer or broken one is refused, bad entries drop', () => {
  assert.deepEqual(parseNotes(null), { ok: true, notes: emptyNotes() });
  assert.deepEqual(parseNotes({ v: 2, agents: {}, tasks: {} }), { ok: false, why: 'newer' });
  for (const raw of [[], 'x', { agents: {}, tasks: {} }, { v: 1, agents: [], tasks: {} }, { v: 1, agents: {} }]) assert.equal(parseNotes(raw).ok, false, JSON.stringify(raw));
  const { notes } = parseNotes({ v: 1, agents: { r1: { text: 'A 等 SCM', at: 1 }, r2: { text: '' }, r3: 7 }, tasks: { w1: { t1: { text: '先别合', at: 2 }, t2: null }, w2: [] } });
  assert.deepEqual(notes, { v: 1, agents: { r1: { text: 'A 等 SCM', at: 1 } }, tasks: { w1: { t1: { text: '先别合', at: 2 } } } });
});

test('a note is one line, clipped by characters without splitting one', () => {
  assert.equal(cleanNote('  问一下 ××\n再说\t\u0007！ '), '问一下 ×× 再说 ！');
  const long = '😀'.repeat(NOTE_MAX + 3);
  const clipped = cleanNote(long);
  assert.equal([...clipped].length, NOTE_MAX);
  assert.equal(clipped, '😀'.repeat(NOTE_MAX), 'no half surrogate pair at the cut');
  assert.equal(cleanNote(' \n '), '');
});

test('set and clear: an empty text removes the note, a task workspace with none goes', () => {
  let n = setAgentNote(emptyNotes(), 'r1', 'B 的方案还没看', { at: 5, title: '方案评审' });
  assert.deepEqual(agentNote(n, 'r1'), { text: 'B 的方案还没看', at: 5, title: '方案评审' });
  n = setTaskNote(n, 'w1', 'feat-x', 'C 卡在 proto 冲突', { at: 6 });
  assert.deepEqual(taskNote(n, 'w1', 'feat-x'), { text: 'C 卡在 proto 冲突', at: 6 });
  assert.deepEqual(noteList(n).map((x) => x.kind), ['task', 'agent'], 'newest first');
  n = setAgentNote(n, 'r1', '  ');
  n = setTaskNote(n, 'w1', 'feat-x', '');
  assert.deepEqual(n, emptyNotes());
});

test('an Agent note goes when no terminal carries its run; no listing prunes nothing', () => {
  let n = setAgentNote(setAgentNote(emptyNotes(), 'live', 'a'), 'gone', 'b');
  assert.equal(pruneAgents(n, null), null, 'a failed listing is not an empty one');
  assert.equal(pruneAgents(n, [{ id: 't1', agent: { run: 'live' } }, { id: 't2', agent: { run: 'gone' } }]), null);
  n = pruneAgents(n, [{ id: 't1', alive: false, agent: { run: 'live' } }, { id: 't3' }]);
  assert.deepEqual(Object.keys(n.agents), ['live']);
});

test('a task note goes when its workspace record retires or drops the task; other workspaces stay', () => {
  let n = setTaskNote(setTaskNote(setTaskNote(emptyNotes(), 'w1', 'keep', 'a'), 'w1', 'retired', 'b'), 'w2', 'other', 'c');
  n = setTaskNote(n, 'w1', 'removed', 'd');
  assert.equal(pruneTasks(n, { id: 'w1' }), null, 'a record without tasks says nothing about them');
  n = pruneTasks(n, { id: 'w1', tasks: [{ name: 'keep' }, { name: 'retired', retired: true }] });
  assert.deepEqual(n.tasks, { w1: { keep: n.tasks.w1.keep }, w2: { other: n.tasks.w2.other } });
  assert.equal(pruneTasks(n, { id: 'w1', tasks: [{ name: 'keep' }] }), null);
});

test('the review: notes count as unfinished once and lead with the Agent row of their run', () => {
  const report = { workspaces: [{ id: 'w1', agents: [{ kind: 'agent', id: 'r1', state: 'waiting' }, { kind: 'agent', id: 'r2', state: 'open' }], tasks: [] }], todos: [] };
  let n = setAgentNote(emptyNotes(), 'r1', '等 SCM', { at: 1 });
  n = setAgentNote(n, 'r2', '明早合', { at: 2 });
  n = setAgentNote(n, 'r9', '窗口外', { at: 3, title: '旧的' });
  n = setTaskNote(n, 'w1', 'feat', '问 ××', { at: 4 });
  assert.equal(unfinishedCount(report), 1);
  assert.equal(unfinishedCount(report, n), 4, 'r1 once, r2, r9 and the task note');
  const rows = notedRows(report, n);
  assert.deepEqual(rows.map((r) => [r.kind, r.run || r.name, r.row?.state ?? null]), [['task', 'feat', null], ['agent', 'r9', null], ['agent', 'r2', 'open'], ['agent', 'r1', 'waiting']]);
});
