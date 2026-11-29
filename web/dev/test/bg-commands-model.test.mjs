// FT120-01: the rows 「后台 N」 opens.
import test from 'node:test';
import assert from 'node:assert/strict';
import { bgRows } from '../../js/bg-commands-model.js';

test('each command says what, for how long and its last lines; no stop button', () => {
  const started = '2026-11-06T10:18:00Z';
  const now = Date.parse('2026-11-06T10:30:05Z');
  const rows = bgRows([
    { id: 'b1', description: '跑全量测试', started, output: true, tail: ['=== RUN TestA', 'ok  loom/a 1.2s'] },
    { id: 'b2', description: '', started: 'x', output: false, note: '读不到输出：不是普通文件' },
    { id: 'b3', description: 'make build', started, output: false },
  ], now);
  assert.deepEqual(rows[0], { id: 'b1', title: '跑全量测试', ran: '已运行 12 分 5 秒', tail: ['=== RUN TestA', 'ok  loom/a 1.2s'], canOpen: true, note: '' });
  assert.deepEqual([rows[1].title, rows[1].ran, rows[1].canOpen, rows[1].note], ['后台命令 b2', '', false, '读不到输出：不是普通文件']);
  assert.equal(rows[2].note, 'Agent 没有说输出写在哪里');
  assert.deepEqual(bgRows(null, now), []);
});
