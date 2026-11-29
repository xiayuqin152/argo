import test from 'node:test';
import assert from 'node:assert/strict';
import { ApiError } from '../../js/host-client.js';
import { failureContext, requestParts, failureDiagnosticText } from '../../js/failure-diagnostics-model.js';

const secret = 'synthetic-not-a-real-secret';

test('allow-listed diagnostics keep exact source identity and strip request query/body', () => {
  const context = failureContext({ hostID: 'alpha', workspace: 'w1', run: 'run-a', task: 'task-a', terminal: 'term-a', state: 'failed', exitCode: 17, errorCode: 'task_failed', gateway: true, prompt: 'do not copy', cwd: '/private/work' });
  const error = new ApiError(500, '启动 Agent 失败', { detail: `token=${secret}; connection refused`, code: 'task_failed' }, `POST /api/agents?token=${secret}&mode=team`);
  error.prompt = 'user prompt must not be copied';
  error.headers = { authorization: `Bearer ${secret}` };
  error.body = { prompt: 'request body must not be copied' };
  const text = failureDiagnosticText({ error, prefix: '启动 Agent 失败：', context, version: { version: '1.2.3', commit: 'abc123', build: 4420 }, at: '2026-11-14T00:00:00Z' });
  for (const expected of ['主机：alpha', '工作区：w1', 'Run：run-a', '任务：task-a', '终端：term-a', '版本：1.2.3', 'Commit：abc123', 'Build：4420', '状态：failed', '退出码：17', '上游/网关：是', 'HTTP status：500', '错误码：task_failed', '请求：POST /api/agents\n']) assert.ok(text.includes(expected), expected);
  assert.ok(text.includes('操作：启动 Agent 失败：'));
  for (const forbidden of [`token=${secret}`, 'connection refused', '原文：', 'user prompt must not be copied', 'request body must not be copied', 'authorization', '/private/work', `?token=${secret}`, 'mode=team']) assert.equal(text.includes(forbidden), false, forbidden);
  assert.deepEqual(requestParts(`POST /api/agents?token=${secret}&mode=team`), { method: 'POST', endpoint: '/api/agents' });
  assert.deepEqual(requestParts('GET /api/health'), { method: 'GET', endpoint: '/api/health' });
});

test('missing metadata stays omitted and version failure is explicit', () => {
  const text = failureDiagnosticText({ error: new Error('plain failure'), context: failureContext({}), versionError: true });
  assert.ok(text.includes('版本：未知（读取失败）'));
  assert.ok(text.includes('错误：未提供可安全显示的错误摘要'));
  assert.equal(text.includes('plain failure'), false);
  for (const forbidden of ['HTTP status', '请求：', 'Run：', '任务：', '终端：', '工作区：', 'undefined', '[object Object]']) assert.equal(text.includes(forbidden), false, forbidden);
});

test('request default and every distinct free-form detail are excluded', () => {
  const request = 'GET /api/browse?path=%2Fsynthetic%2Fcwdneedle';
  const fallback = new ApiError(500, 'browse failed', null, request);
  assert.equal(fallback.detail, request);
  const text = failureDiagnosticText({ error: fallback, context: failureContext({ hostID: 'host-a' }) });
  assert.ok(text.includes('请求：GET /api/browse'));
  for (const forbidden of ['cwdneedle', '?path=', '原文：', 'browse failed']) assert.equal(text.includes(forbidden), false, forbidden);

  const distinct = new ApiError(500, 'browse failed', { detail: 'server detail without query' }, request);
  const excluded = failureDiagnosticText({ error: distinct, context: failureContext({ hostID: 'host-a' }) });
  assert.equal(excluded.includes('server detail without query'), false);
  assert.equal(excluded.includes(request), false);
});

test('failureContext snapshots primitives and drops nested/private values', () => {
  const context = failureContext({ hostID: 'alpha', workspace: 'w1', run: 'run-a', task: { nested: 'drop' }, exitCode: 0, upstream: false, headers: { token: 'drop' } });
  assert.deepEqual({ ...context }, { hostID: 'alpha', workspace: 'w1', run: 'run-a', exitCode: '0', upstream: '否' });
  assert.equal(Object.isFrozen(context), true);
});
