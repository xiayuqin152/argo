// node --test web/dev/test/ — 「重启 Agent」 decisions (FT13-02, web/js/restart-model.js).
import test from 'node:test';
import assert from 'node:assert/strict';
import { restartBlock, busyNow, batchText } from '../../js/restart-model.js';

test('Claude Code / Codex Agents with a terminal may be restarted, in any state', () => {
  for (const [a, blocked] of [
    [{ engine: 'claude', terminal: 't1', state: 'done' }, false],
    [{ engine: 'codex', terminal: 't1', state: 'working' }, false],
    [{ engine: 'other', terminal: 't1', state: 'done' }, true],
    [{ engine: 'claude', terminal: '', state: 'done' }, true],
    [null, true],
  ]) assert.equal(!!restartBlock(a), blocked, JSON.stringify(a));
  assert.deepEqual(['working', 'waiting', 'done', 'error'].map((state) => busyNow({ state })), [true, true, false, false]);
});

test('the batch summary counts restarted, busy and failed Agents', () => {
  assert.deepEqual(batchText([{ res: {} }, { res: {} }, { busy: 'x' }, { error: '「C」没能重新启动' }]),
    { text: '已重启 2 个 Agent，接着原会话，1 个正在运行这一轮，没有重启，1 个失败：「C」没能重新启动', kind: 'err' });
  assert.equal(batchText([{ busy: 'x' }]).kind, 'warn');
  assert.equal(batchText([]).text, '没有重启任何 Agent');
});
