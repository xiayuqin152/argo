import test from 'node:test';
import assert from 'node:assert/strict';
import { externalCompactCommand } from '../../js/external-sessions-model.js';

test('external compact uses the existing context warning and requires an idle tmux CLI', () => {
  const row = { engine: 'codex', live: true, delivery: 'tmux', status: 'idle', turnState: 'done', usage: { context: 190000, window: 200000, source: 'codex' } };
  assert.equal(externalCompactCommand(row), '/compact');
  for (const patch of [{ status: 'busy' }, { status: 'shell' }, { status: 'waiting' }, { interrupted: true }, { live: false }, { delivery: '' }, { delivery: 'screen' }, { usage: { context: 1000, window: 200000 } }]) {
    assert.equal(externalCompactCommand({ ...row, ...patch }), '', JSON.stringify(patch));
  }
  assert.equal(externalCompactCommand({ ...row, engine: 'claude', usage: { context: 190000, window: 0 } }), '/compact', 'unknown native window stays a manual action without an invented warning');
});
