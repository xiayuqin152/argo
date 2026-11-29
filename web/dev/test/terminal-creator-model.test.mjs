import test from 'node:test';
import assert from 'node:assert/strict';
import { terminalCreatorLabel, terminalCreatorLines, terminalResourceStatus, terminalTaskStatus } from '../../js/terminal-creator-model.js';

test('terminal creator shows exact execution and independent live/task states', () => {
  const info = { alive: true, creator: { execution: 'exec-1', name: 'creator worker', state: 'done', outcome: 'reported_done' } };
  const lines = terminalCreatorLines(info);
  assert.equal(lines[0], '创建任务：creator worker（exec-1）');
  assert.match(lines[1], /worker 汇报完成/);
  assert.equal(lines[2], '终端状态：终端进程仍存活');
  assert.equal(terminalCreatorLabel({ execution: 'exec-1', name: 'exec-1' }), 'exec-1');
});

test('blocked/partial reports are not rewritten as success', () => {
  assert.match(terminalTaskStatus({ state: 'done', outcome: 'blocked' }), /worker 受阻/);
  assert.match(terminalTaskStatus({ state: 'done', outcome: 'partial' }), /worker 部分完成/);
});

test('legacy, read failure and exited terminal stay explicit', () => {
  assert.deepEqual(terminalCreatorLines({ alive: false, exitCode: 0 }), [
    '创建任务：未记录',
    '终端状态：终端已退出（exit 0）；输出记录保留',
  ]);
  assert.match(terminalTaskStatus({ state: 'unknown', error: 'meta missing' }), /^未知（meta missing）$/);
  assert.equal(terminalResourceStatus({ alive: false, exitCode: 3 }), '终端已退出（exit 3）；输出记录保留');
  assert.equal(terminalResourceStatus({ alive: false }), '终端已退出（exit 未知）；输出记录保留');
  assert.equal(terminalResourceStatus(null), '终端状态未知');
});
