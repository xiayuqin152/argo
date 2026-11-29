import test from 'node:test';
import assert from 'node:assert/strict';
import { uiStatus, stateLabel, attention, topAgent } from '../../js/agentstate.js';
import { buildTree, rootKey, needsYou, topStatus } from '../../js/contexts.js';

test('permission request uses card state and attention even when native status remains active', () => {
  const working = { run: 'working', status: 'active', state: 'working', stateText: '运行中', attention: 1 };
  const permission = { run: 'permission', status: 'active', state: 'waiting', stateText: '等你回答', attention: 5 };
  const error = { run: 'error', status: 'active', state: 'error', stateText: '上游出错', attention: 4 };
  assert.equal(uiStatus(permission), 'waiting');
  assert.equal(stateLabel(permission), '等你回答');
  assert.equal(attention(permission), 5);
  assert.equal(needsYou([permission]), true);
  assert.equal(needsYou([error]), false);
  assert.equal(topAgent([working, error, permission]), permission);
  assert.equal(topStatus([working, error, permission]), 'waiting');
  const roots = [{ path: '/repo/a', name: 'working' }, { path: '/repo/b', name: 'permission' }];
  const tree = buildTree({ roots }, {
    agents: new Map([[rootKey('/repo/a'), [working]], [rootKey('/repo/b'), [permission]]]),
    focus: new Set(roots.map((r) => r.path)),
  });
  assert.deepEqual(tree.main.map((r) => [r.name, r.status, r.need, r.attention]), [
    ['permission', 'waiting', true, 5], ['working', 'working', false, 1],
  ]);
});
