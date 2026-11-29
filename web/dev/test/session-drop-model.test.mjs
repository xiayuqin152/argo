import test from 'node:test';
import assert from 'node:assert/strict';
import { SESSION_DRAG_TYPE, sessionDragEnabled, sessionDragPayload, sessionDropHostMatches, sessionDropPlacement } from '../../js/session-drop-model.js';

test('history drag keeps the Vault MIME and bounded engine/id payload', () => {
  assert.equal(SESSION_DRAG_TYPE, 'application/x-argo-session');
  assert.equal(sessionDragPayload({ engine: 'claude', id: 'abc', title: 'not in the payload' }), '{"engine":"claude","id":"abc"}');
});

test('desktop non-empty sessions drag; empty sessions and touch keep buttons only', () => {
  assert.equal(sessionDragEnabled({ id: 'a', empty: false }), true);
  assert.equal(sessionDragEnabled({ id: 'a', empty: true }), false);
  assert.equal(sessionDragEnabled({ id: 'a', empty: false }, true), false);
  assert.equal(sessionDragEnabled(null), false);
});

test('a session drops only on a pane of the host that owns it', () => {
  assert.equal(sessionDropHostMatches('self', 'self', 'self'), true);
  assert.equal(sessionDropHostMatches('mac', 'self', 'self'), false);
  assert.equal(sessionDropHostMatches('mac', 'mac', 'self'), false);
  assert.equal(sessionDropHostMatches('', 'self', 'self'), false);
});

test('four edges split beside the target; center and strip open a tab in its context', () => {
  for (const edge of ['left', 'right', 'top', 'bottom']) {
    assert.deepEqual(sessionDropPlacement({ kind: 'pane', edge, nextTo: 'terminal:1', context: 'task:t' }), { nextTo: 'terminal:1', placement: edge, context: 'task:t' });
  }
  assert.deepEqual(sessionDropPlacement({ kind: 'pane', edge: '', nextTo: 'session-vault:w', context: 'root:/w' }), { placement: 'tab', context: 'root:/w' });
  assert.deepEqual(sessionDropPlacement({ kind: 'strip', beforeId: 'tab-2', context: 'task:t' }), { placement: 'tab', context: 'task:t' });
  assert.deepEqual(sessionDropPlacement({ kind: 'strip', beforeId: 'tab-2' }), { placement: 'tab', context: '' });
  assert.deepEqual(sessionDropPlacement(null), { placement: 'tab', context: '' });
});
