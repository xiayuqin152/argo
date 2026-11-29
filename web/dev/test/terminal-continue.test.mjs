import { test } from 'node:test';
import assert from 'node:assert/strict';
import { terminalContinueText } from '../../js/terminal-continue-model.js';
import { unmanagedAgents } from '../../js/manual-agents.js';
import { agentRows } from '../../js/sidebar-model.js';

test('unmanaged retry survives card and sidebar models without a run', () => {
  const cont = { id: 'retry-1', status: 'pending', wakeAt: '2026-11-11T12:30:00Z', autoRound: 2, autoLimit: 3 };
  const t = { id: 't1', ws: 'w1', alive: true, unmanaged: { engine: 'codex', state: 'error', continue: cont } };
  assert.deepEqual(unmanagedAgents(new Map([['t1', t]]))[0].terminalContinue, cont);
  assert.deepEqual(agentRows('w1', [], [t])[0].terminalContinue, cont);
  assert.match(terminalContinueText(cont), /^上游中断，\d\d:\d\d 第 2\/3 次自动续跑$/);
  assert.equal(terminalContinueText({ ...cont, status: 'discarded', reason: '输入框有内容，已停止自动续跑' }), '输入框有内容，已停止自动续跑');
  assert.equal(terminalContinueText(null), '');
});
