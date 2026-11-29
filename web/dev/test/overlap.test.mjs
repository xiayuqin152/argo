// Same-file hints (FT10-03). node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { overlapSummary, sameFileRows, alsoText, cardOf } from '../../js/overlap-model.js';

const B = { run: 'b', ws: 'w2', title: '修复 | 登录' };

test('the row/tab chip counts files and names who else changed them', () => {
  assert.equal(overlapSummary({ overlaps: [] }), null);
  assert.equal(overlapSummary({ overlaps: [{ path: '/r/x.go', agents: [] }] }), null);
  const one = overlapSummary({ overlaps: [{ path: '/r/src/handler.go', rel: 'src/handler.go', agents: [B, { run: 'c' }] }] });
  assert.equal(one.short, '同改 1');
  assert.equal(one.label, 'handler.go 也被 修复 | 登录、Agent 改过');
  assert.match(one.title, /^src\/handler\.go 也被 修复 \| 登录、Agent 改过\n点击查看$/);
  const many = overlapSummary({ overlaps: Array.from({ length: 10 }, (_, i) => ({ path: `/r/f${i}.go`, agents: [B] })) });
  assert.equal(many.short, '同改 10');
  assert.equal(many.label, '10 个文件也被其他 Agent 改过');
  assert.match(many.title, /另有 2 个文件\n点击查看$/);
});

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
  assert.equal(alsoText(rows[2].agents), '也被 修复 | 登录 改过');
  assert.deepEqual(sameFileRows(null), []);
});

test('the other Agent is found in any workspace listing', () => {
  const byWs = new Map([['w1', [{ run: 'a', ws: 'w1' }]], ['w2', [{ run: 'b', ws: 'w2', terminal: 't2' }]]]);
  assert.equal(cardOf(byWs, 'b').terminal, 't2');
  assert.equal(cardOf(byWs, 'gone'), null);
});
