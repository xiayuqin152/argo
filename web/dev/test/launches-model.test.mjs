// FT72-01 pending-launch placeholder rules. node --test web/dev/test/launches-model.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { logLines, launchPhase, waitStart, clockText, planLaunches } from '../../js/launches-model.js';

test('logLines keeps the last 8 lines without trailing blanks', () => {
  const tail = Array.from({ length: 12 }, (_, i) => `l${i + 1}`).join('\n') + '\n\n';
  assert.equal(logLines(tail), 'l5\nl6\nl7\nl8\nl9\nl10\nl11\nl12');
  for (const empty of ['', null, undefined, '\n \n']) assert.equal(logLines(empty), '');
  assert.equal(logLines('一行中文'), '一行中文');
});

test('launchPhase tells a setup failure, an unreadable setup state and a launch failure apart', () => {
  for (const [v, want] of [
    [{ state: 'waiting' }, 'waiting'],
    [{ state: 'launching' }, 'launching'],
    [{ state: 'blocked' }, 'setup-failed'],
    [{ state: 'blocked', setup: { state: 'failed' } }, 'setup-failed'],
    [{ state: 'blocked', setup: { state: 'unknown', error: '工作树初始化状态未知：x' } }, 'setup-unknown'],
    [{ state: 'blocked', error: '启动 Agent 失败：x' }, 'launch-failed'],
    [{ state: 'started' }, 'started'],
  ]) assert.equal(launchPhase(v), want, JSON.stringify(v));
});

test('waitStart is the running initialisation start, else the request time', () => {
  const created = '2026-11-06T01:00:00Z', started = '2026-11-06T01:00:05Z';
  assert.equal(waitStart({ created, setup: { state: 'running', started } }), Date.parse(started));
  assert.equal(waitStart({ created, setup: { state: 'failed', started } }), Date.parse(created));
  assert.equal(waitStart({ created }), Date.parse(created));
  assert.equal(waitStart({}), null);
});

test('clockText ticks in whole seconds', () => {
  for (const [ms, want] of [[0, '0:00'], [7999, '0:07'], [185000, '3:05'], [3729000, '1:02:09'], [-5, '0:00']]) assert.equal(clockText(ms), want);
});

test('planLaunches adds missing placeholders, swaps started ones, drops forgotten ones', () => {
  const list = [
    { id: 'a', state: 'waiting' },
    { id: 'b', state: 'blocked' },
    { id: 'c', state: 'started', terminal: { id: 't1' } },
    { id: 'd', state: 'started', terminal: { id: 't2' } },
  ];
  const plan = planLaunches(list, new Set(['b', 'c', 'gone']));
  assert.deepEqual(plan.add.map((v) => v.id), ['a']);
  assert.deepEqual(plan.start.map((v) => v.id), ['c']); // d has no placeholder here: nothing to swap
  assert.deepEqual(plan.drop, ['gone']);
});
