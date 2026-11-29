import test from 'node:test';
import assert from 'node:assert/strict';
import { failureDetail, failureSummary } from '../../js/team-model.js';

const task = overrides => ({ state: 'failed', errorCode: 'task_exit', errorSummary: '任务异常结束（退出码 1）', ...overrides });

test('generic process failure exposes the first raw reason without classifying it', () => {
  const error = 'You’ve hit your usage limit. Try again at 8:15 PM.；You’ve hit your usage limit. Try again at 8:15 PM.；exit status 1';
  const card = task({ error });
  assert.deepEqual(failureDetail(card), { message: card.errorSummary + '：You’ve hit your usage limit. Try again at 8:15 PM.', detail: error });
  assert.equal(failureSummary(card), card.errorSummary);
  assert.doesNotMatch(failureDetail(card).message, /额度|认证|权限/);
  assert.equal(failureDetail(task({ error: 'unrecognized provider response' })).message, card.errorSummary + '：unrecognized provider response');
});

test('explicit errors, exit-only failures and protocol failures do not gain duplicate reasons', () => {
  for (const card of [
    task({ error: 'exit status 1' }),
    task({ error: '没有执行权限：/bin/tool', errorCode: 'exec_permission', errorSummary: '没有执行权限：/bin/tool' }),
    task({ error: 'invalid frame', protocolError: 'invalid frame', outcome: 'protocol_error' }),
    task({ error: 'already visible', errorSummary: 'already visible' }),
    task({ error: 'plain failure', errorSummary: '' }),
  ]) assert.equal(failureDetail(card).message, failureSummary(card));
});

test('redaction precedes excerpt clipping and stack traces remain in collapsed detail data', () => {
  const secret = 'synthetic-secret-for-redaction-123456';
  const error = `Authorization: Bearer ${secret}\nError: failed\n    at trace (/fixture.js:1:1)`;
  const view = failureDetail(task({ error }));
  assert.ok(!view.message.includes(secret));
  assert.ok(!view.detail.includes(secret));
  assert.match(view.message, /\*\*\*/);
  assert.ok(!view.message.includes('at trace'));
  assert.ok(view.detail.includes('at trace'));
  const long = failureDetail(task({ error: '错'.repeat(181) + '\nsecond line' }));
  assert.equal(long.message, '任务异常结束（退出码 1）：' + '错'.repeat(180) + '…');
  assert.ok(!long.message.includes('second line'));
});
