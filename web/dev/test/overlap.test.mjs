// Same-file hints (FT10-03). node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { sameFileRows, cardOf } from '../../js/overlap-model.js';

const B = { run: 'b', ws: 'w2', title: '修复 | 登录' };

test('session pane rows: team conflicts with member ids, then other runs', () => {
  const rows = sameFileRows({
    conflicts: [
      { label: 'x.go', path: '/r/x.go', owners: ['主 Agent', 'worker'], members: [{ id: 'lead', name: '主 Agent' }, { id: 'm1', name: 'worker' }] },
      { label: 'y.go', path: '/r/y.go', owners: ['a', 'b'] }, // an older loomd without members
      { label: 'z.go', path: '/r/z.go', owners: ['a'], members: [{ id: 'm1', name: 'a' }] },
    ],
    overlaps: [{ path: '/r/a [1]*.go', rel: 'a [1]*.go', agents: [B] }, { path: '/r/none.go', agents: [] }],
  });
  assert.deepEqual(rows.map((r) => [r.kind, r.name]), [['team', 'x.go'], ['team', 'y.go'], ['run', 'a [1]*.go']]);
  assert.deepEqual(rows[0].members.map((m) => m.id), ['lead', 'm1']);
  assert.deepEqual(rows[1].members, [{ id: null, name: 'a' }, { id: null, name: 'b' }]);
  assert.deepEqual(rows[2].agents, [B]);
  assert.deepEqual(sameFileRows(null), []);
});

test('the other Agent is found in any workspace listing', () => {
  const byWs = new Map([['w1', [{ run: 'a', ws: 'w1' }]], ['w2', [{ run: 'b', ws: 'w2', terminal: 't2' }]]]);
  assert.equal(cardOf(byWs, 'b').terminal, 't2');
  assert.equal(cardOf(byWs, 'gone'), null);
});
