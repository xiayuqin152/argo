// node --test web/dev/test/ — 「打断」 decisions (FT13-01, web/js/interrupt-model.js).
import test from 'node:test';
import assert from 'node:assert/strict';
import { interruptBlock, resultText, batchText, turnCheckpoint, liveMark } from '../../js/interrupt-model.js';

test('only a working Claude Code / Codex run (wrappers are engine claude) can be interrupted', () => {
  for (const [a, blocked] of [
    [{ engine: 'claude', state: 'working' }, false],
    [{ engine: 'codex', state: 'working' }, false],
    [{ engine: 'other', state: 'working' }, true],
    [{ engine: 'claude', state: 'waiting' }, true],
    [{ engine: 'claude', state: 'done' }, true],
    [null, true],
  ]) assert.equal(!!interruptBlock(a), blocked, JSON.stringify(a));
  assert.match(interruptBlock({ engine: 'other', state: 'working' }), /终端里打断/);
});

test('result and batch texts say what happened', () => {
  assert.equal(resultText({ sent: true, stopped: true, held: 2 }, 'A'), '已打断「A」，2 条排队消息暂停送达');
  assert.match(resultText({ sent: true, stopped: false }, 'A'), /还没有停下/);
  assert.match(resultText({ sent: false, reason: 'idle' }, 'A'), /没有发送 Esc/);
  assert.equal(resultText({ sent: false, reason: 'not_working' }, 'A'), '「A」已经停下了');
  const b = batchText([{ res: { sent: true, stopped: true } }, { res: { sent: true, stopped: true } }, { res: { sent: false } }, { error: '「C」ptyd down' }]);
  assert.deepEqual(b, { text: '已打断 2 个 Agent，1 个已经停下，1 个失败：「C」ptyd down', kind: 'err' });
  assert.equal(batchText([{ res: { sent: true, stopped: false } }]).kind, 'warn');
});

test("the turn's checkpoint is the run's newest automatic one; older than the turn is not exact", () => {
  const since = '2026-11-05T10:00:00Z';
  const list = [
    { id: 'm', trigger: 'manual', created: '2026-11-05T10:00:05Z' },
    { id: 'o', trigger: 'auto', run: 'other', created: '2026-11-05T10:00:04Z' },
    { id: 'now', trigger: 'auto', run: 'r', created: '2026-11-05T10:00:00.400Z' },
    { id: 'old', trigger: 'auto', run: 'r', created: '2026-11-05T09:58:30Z' },
  ];
  assert.deepEqual(turnCheckpoint(list, 'r', since), { cp: list[2], exact: true });
  assert.deepEqual(turnCheckpoint(list.slice(3), 'r', since), { cp: list[3], exact: false });
  assert.equal(turnCheckpoint(list.slice(0, 2), 'r', since), null);
  assert.equal(turnCheckpoint(list, 'r', '').exact, false); // unknown start: never claimed exact
});

test('the 「已打断」 mark lasts until a newer turn starts', () => {
  const mark = { turnStartedAt: '2026-11-05T10:00:00Z' };
  assert.equal(liveMark(mark, { state: 'done', stateStartedAt: '2026-11-05T10:01:00Z' }), mark);
  assert.equal(liveMark(mark, { state: 'working', stateStartedAt: '2026-11-05T10:00:00Z' }), mark); // card not updated yet
  assert.equal(liveMark(mark, { state: 'working', stateStartedAt: '2026-11-05T10:02:00Z' }), null);
  assert.equal(liveMark(null, null), null);
});
