// err_proto: the page reads loomd's {error, detail, code} through ApiError and
// shows summary + 「详情」; any other thrown value has a summary only.
import test from 'node:test';
import assert from 'node:assert/strict';
import { errorParts, copyText } from '../../js/error-model.js';
import { ApiError } from '../../js/api.js';

test('ApiError carries the three fields of the error body', () => {
  const e = new ApiError(400, '找不到命令 foo，确认已经安装并在 PATH 里', { error: '找不到命令 foo，确认已经安装并在 PATH 里', detail: 'exec: "foo": executable file not found in $PATH', code: 'exec_not_found' });
  assert.equal(e.detail, 'exec: "foo": executable file not found in $PATH');
  assert.equal(e.code, 'exec_not_found');
  assert.deepEqual(errorParts(e), { summary: '找不到命令 foo，确认已经安装并在 PATH 里', detail: 'exec: "foo": executable file not found in $PATH', code: 'exec_not_found' });
  const bare = new ApiError(500, '请求失败（HTTP 500）', null);
  assert.deepEqual(errorParts(bare), { summary: '请求失败（HTTP 500）', detail: '', code: '' });
  // A body whose detail is not a string (an older structured field) is not
  // taken for the original text.
  assert.equal(new ApiError(409, 'x', { error: 'x', detail: { kind: 'archive' } }).detail, '');
});

test('other thrown values have a summary and never [object Object]', () => {
  assert.deepEqual(errorParts(new TypeError('Failed to fetch')), { summary: 'Failed to fetch', detail: '', code: '' });
  assert.deepEqual(errorParts('只是文字'), { summary: '只是文字', detail: '', code: '' });
  assert.equal(errorParts({ type: 'x' }).summary, '未知错误');
  assert.equal(errorParts(null).summary, '未知错误');
  assert.deepEqual(errorParts({ error: '摘要', detail: '原文' }), { summary: '摘要', detail: '原文', code: '' });
  // A DOMException's numeric code is not a machine code.
  assert.equal(errorParts({ message: 'denied', code: 18 }).code, '');
  // A detail that only repeats the summary is not shown twice.
  assert.equal(errorParts({ message: 'same', detail: 'same' }).detail, '');
});

test('copy puts the visible line above the original text', () => {
  assert.equal(copyText('新建终端失败：找不到命令 foo', 'exec: "foo": not found'), '新建终端失败：找不到命令 foo\n\nexec: "foo": not found');
  assert.equal(copyText('只有摘要', ''), '只有摘要');
});
