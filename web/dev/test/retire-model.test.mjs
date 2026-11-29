// UD-05: list Agents idle for 24 h, then retire only what is still idle.
import test from 'node:test';
import assert from 'node:assert/strict';
import { idleAgents, isIdle, retireConfirmed, IDLE_RETIRE_MS } from '../../js/retire-model.js';

const t0 = Date.parse('2026-11-06T12:00:00Z');
const ago = (ms) => new Date(t0 - ms).toISOString();
const card = (run, over = {}) => ({ run, terminal: 't-' + run, title: run, state: 'done', stateStartedAt: ago(2 * 86400e3), ...over });

test('idle means finished, open and quiet for 24 h', () => {
  const cases = [
    ['done 2 days', card('a'), true],
    ['done 23 h', card('a', { stateStartedAt: ago(IDLE_RETIRE_MS - 60e3) }), false],
    ['interrupted 2 days', card('a', { interrupted: true }), true],
    ['never started, created 3 days ago', card('a', { stateStartedAt: '0001-01-01T00:00:00Z', created: ago(3 * 86400e3) }), true],
    ['working', card('a', { state: 'working' }), false],
    ['waiting', card('a', { state: 'waiting' }), false],
    ['error', card('a', { state: 'error' }), false],
    ['no terminal', card('a', { terminal: '' }), false],
    // BG152-01: a finished turn whose background commands (dev server, load test) still run is not idle.
    ['done 2 days, 2 background commands running', card('a', { backgroundCommands: 2 }), false],
  ];
  for (const [name, a, want] of cases) assert.equal(isIdle(a, t0), want, name);
});

test('the list spans workspaces, oldest first, with days', () => {
  const byWs = new Map([['w1', [card('new', { stateStartedAt: ago(30 * 3600e3) }), card('busy', { state: 'working' })]], ['w2', [card('old', { stateStartedAt: ago(4 * 86400e3 + 5e3) })]]]);
  const list = idleAgents(byWs, (id) => ({ w1: '主线', w2: '实验' })[id], t0);
  assert.deepEqual(list.map((x) => [x.run, x.workspace, x.days]), [['old', '实验', 4], ['new', '主线', 1]]);
});

test('retire re-checks each Agent at execution time and survives a failed close', async () => {
  const list = idleAgents(new Map([['w', [card('a'), card('b'), card('c'), card('d'), card('e'), card('a2')]]]), undefined, t0);
  // Between the list and the confirmation: b started working, c's terminal was
  // closed elsewhere, d's terminal id changed (reopened), a2 started a
  // background command.
  const now = new Map(list.map((x) => [x.run, card(x.run)]));
  now.set('b', card('b', { state: 'working' }));
  now.delete('c');
  now.set('d', card('d', { terminal: 't-other' }));
  now.set('a2', card('a2', { backgroundCommands: 1 })); // started a background command after the list
  const calls = [];
  const close = async (id) => {
    assert.equal(typeof id, 'string');
    calls.push(id);
    if (id === 't-a') throw Object.assign(new Error('ptyd 无响应'), { status: 502 });
    if (id === 't-e') throw Object.assign(new Error('gone'), { status: 404 });
  };
  const r = await retireConfirmed(list, { current: (run) => now.get(run) || null, close, now: () => t0 });
  assert.deepEqual(calls, ['t-a', 't-e'], 'only Agents still idle are closed, with their own terminal id');
  assert.deepEqual(r.closed.map((x) => x.run), ['e'], '404 counts as closed');
  assert.deepEqual(r.failed.map((x) => [x.run, x.error]), [['a', 'ptyd 无响应']]);
  assert.deepEqual(r.skipped.map((x) => x.run).sort(), ['a2', 'b', 'c', 'd']);
});
