// WF-19: review row targets and the once-a-day 「昨天没做完」 hint.
import test from 'node:test';
import assert from 'node:assert/strict';
import { rowTarget, requirementTarget, markdownWithout, unfinishedCount, hintDue, markHint, hintRange, recheckDue, HINT_KEY, rowName, outgoing, effectCounts } from '../../js/digest-model.js';
import { dateIn } from '../../js/tz.js';

test('a review row opens its Agent (with its native session) or its background task', () => {
  assert.deepEqual(rowTarget({ kind: 'agent', id: 'run1', workspaceId: 'w1', engine: 'claude', session: 's1' }),
    { kind: 'agent', id: 'run1', ws: 'w1', engine: 'claude', session: 's1' });
  assert.deepEqual(rowTarget({ kind: 'agent', id: 'run2' }), { kind: 'agent', id: 'run2', ws: '', engine: '', session: '' });
  assert.deepEqual(rowTarget({ kind: 'task', id: 't1', workspaceId: 'w1' }), { kind: 'task', id: 't1', ws: 'w1' });
  for (const row of [null, {}, { kind: 'agent' }, { kind: 'agent', id: '' }, { kind: 'race', id: 'r1' }]) assert.equal(rowTarget(row), null);
});

test('a requirement row opens the task that completed it, nothing otherwise (FT24-01)', () => {
  assert.deepEqual(requirementTarget({ id: '2', run: 'r1', status: 'done', task: 't1', workspaceId: 'w1' }), { kind: 'task', id: 't1', ws: 'w1' });
  for (const q of [null, { id: '1', status: 'done' }, { id: '1', status: 'open', task: '' }]) assert.equal(requirementTarget(q), null);
});

test('unticked 合入 subjects leave the copy one line each (FT24-02)', () => {
  const md = '## 合入\n- web：同名\n- web：同名\n- server：保留\n- 计数行';
  assert.equal(markdownWithout(md, []), md);
  assert.equal(markdownWithout(md, ['- web：同名']), '## 合入\n- web：同名\n- server：保留\n- 计数行');
  assert.equal(markdownWithout(md, ['- web：同名', '- web：同名', '- 不存在']), '## 合入\n- server：保留\n- 计数行');
});

test('unfinished = waiting and 等你看结果 rows plus open plans, one Agent counted once', () => {
  const report = {
    workspaces: [
      { agents: [{ kind: 'agent', id: 'a', state: 'waiting' }, { kind: 'agent', id: 'b', state: 'done' }, { kind: 'agent', id: 'c', state: 'error' }],
        tasks: [{ kind: 'task', id: 't', state: 'waiting' }] },
      { agents: [{ kind: 'agent', id: 'd', state: 'running' }, { kind: 'agent', id: 'i', state: 'idle' }] },
    ],
    todos: [{ kind: 'agent', id: 'a' }, { kind: 'agent', id: 'd' }],
  };
  assert.equal(unfinishedCount(report), 4); // a (waiting + plan), t, d, i (a finished turn to read)
  assert.equal(unfinishedCount({ workspaces: [], todos: [] }), 0);
  assert.equal(unfinishedCount(null), 0);
});

test('the hint is due once per day of the user zone and survives a reload', () => {
  const store = new Map();
  const storage = { getItem: (k) => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)) };
  // 00:30 in Shanghai is still 11-04 in UTC: the key is the user zone's day.
  const day = dateIn('Asia/Shanghai', new Date('2026-11-04T16:30:00Z'));
  assert.equal(day, '2026-11-05');
  assert.equal(hintDue(day, storage), true);
  markHint(day, storage);
  assert.equal(store.get(HINT_KEY), day);
  assert.equal(hintDue(day, storage), false, 'a reload or another tab the same day');
  assert.equal(hintDue('2026-11-06', storage), true, 'the next day');
  const broken = { getItem: () => { throw new Error('denied'); }, setItem: () => { throw new Error('denied'); } };
  assert.equal(hintDue(day, broken), false, 'without storage the hint stays quiet instead of repeating');
  assert.doesNotThrow(() => markHint(day, broken));
});

// FT143-03: a row reads its title plus loomd's same-name suffix, as the sidebar does.
test('rowName: title, then the suffix when one is given', () => {
  assert.equal(rowName({ title: 'fix-card', nameTag: 'dscc · 07:41' }), 'fix-card · dscc · 07:41');
  assert.equal(rowName({ title: 'fix-card' }), 'fix-card');
});

test('the hint window starts on the last hinted day, at most 7 days back (FT148-02)', () => {
  const today = '2026-11-09'; // a Monday
  for (const [last, want] of [
    ['', { from: '2026-11-08', to: '2026-11-08', label: '昨天' }],          // never hinted: yesterday
    ['2026-11-08', { from: '2026-11-08', to: '2026-11-08', label: '昨天' }],
    ['2026-11-06', { from: '2026-11-06', to: '2026-11-08', label: '周五以来' }], // Friday's leftovers
    ['2026-10-20', { from: '2026-11-02', to: '2026-11-08', label: '11-02 以来' }], // capped at 7 days
  ]) assert.deepEqual(hintRange(last, today), want, last || 'none');
  assert.equal(hintRange('2026-11-09', today), null, 'already hinted today');
});

test('a present report re-checks the hint only on a new day of the user zone (FT148-02)', () => {
  const zone = 'Asia/Shanghai';
  const at = (iso) => new Date(iso);
  assert.equal(recheckDue({ zone: '', day: '' }, at('2026-11-09T01:00:00Z')), true, 'never checked');
  assert.equal(recheckDue({ zone, day: '2026-11-09' }, at('2026-11-09T15:59:00Z')), false, '23:59 the same day');
  assert.equal(recheckDue({ zone, day: '2026-11-09' }, at('2026-11-09T16:00:00Z')), true, 'Shanghai midnight');
});

test('提交与对外操作 keeps Agents and tasks with commits or effects, counts by kind (FT4-05)', () => {
  const push = { kind: 'agent', id: 'a', effects: [{ what: '推送到远端' }, { what: '强制推送' }, { what: '推送到远端' }] };
  const w = { agents: [push, { kind: 'agent', id: 'b', commits: 0 }, { kind: 'agent', id: 'c' }], tasks: [{ kind: 'task', id: 't', commits: 2 }] };
  assert.deepEqual(outgoing(w).map((a) => a.id), ['a', 't']);
  assert.deepEqual(outgoing({}), []);
  assert.equal(effectCounts(push.effects), '推送到远端 ×2、强制推送 ×1');
  assert.equal(effectCounts(undefined), '');
});
