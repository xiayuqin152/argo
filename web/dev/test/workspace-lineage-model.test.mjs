import test from 'node:test';
import assert from 'node:assert/strict';
import { workspaceLineage, visibleLineage, lineageChildren, parentCandidates } from '../../js/workspace-lineage-model.js';

const ws = (id, projectId, parentId = '') => ({ id, projectId, name: id, parentId });

test('lineage is a stable pre-order forest with depths and ancestor ids', () => {
  const rows = workspaceLineage([
    ws('root', 'p1'), ws('child', 'p1', 'root'), ws('grand', 'p2', 'child'),
    ws('other-root', 'p2'), ws('child-2', 'p1', 'root'), ws('orphan', 'p3', 'missing'),
  ]);
  assert.deepEqual(rows.map((r) => [r.id, r.depth, r.rootProjectId, r.parentId]), [
    ['root', 0, 'p1', ''], ['child', 1, 'p1', 'root'], ['grand', 2, 'p1', 'child'],
    ['child-2', 1, 'p1', 'root'], ['other-root', 0, 'p2', ''], ['orphan', 0, 'p3', ''],
  ]);
  assert.deepEqual(rows[2].ancestorIds, ['root', 'child']);
  assert.equal(rows[0].hasChildren, true);
  assert.equal(rows[2].hasChildren, false);
  assert.deepEqual(lineageChildren([ws('a', 'p'), ws('b', 'p', 'a'), ws('c', 'p', 'a'), ws('d', 'p', 'b')], 'a').map((w) => w.id), ['b', 'c']);
});

test('collapse hides every descendant, not unrelated roots or siblings', () => {
  const rows = workspaceLineage([ws('a', 'p'), ws('b', 'p', 'a'), ws('c', 'p', 'b'), ws('d', 'p', 'a'), ws('e', 'p')]);
  assert.deepEqual(visibleLineage(rows, new Set(['a'])).map((r) => r.id), ['a', 'e']);
  assert.deepEqual(visibleLineage(rows, new Set(['b'])).map((r) => r.id), ['a', 'b', 'd', 'e']);
  assert.deepEqual(visibleLineage(rows, new Set(['a', 'b']), true).map((r) => r.id), ['a', 'b', 'c', 'd', 'e']);
});

test('parent candidates exclude self and all descendants but allow another Project', () => {
  const rows = [ws('root', 'p1'), ws('child', 'p1', 'root'), ws('grand', 'p1', 'child'), ws('other', 'p2')];
  assert.deepEqual(parentCandidates(rows, 'root').map((w) => w.id), ['other']);
  assert.deepEqual(parentCandidates(rows, 'child').map((w) => w.id), ['root', 'other']);
  assert.deepEqual(parentCandidates(rows, 'grand').map((w) => w.id), ['root', 'child', 'other']);
});

test('pinned subset keeps lineage without admitting unpinned rows', () => {
  const all = [ws('root', 'p1'), ws('child', 'p1', 'root'), ws('grand', 'p2', 'child'), ws('unpinned', 'p1', 'root')];
  const pinned = all.filter((w) => w.id !== 'unpinned');
  const rows = workspaceLineage(pinned);
  assert.deepEqual(rows.map((r) => [r.id, r.depth]), [['root', 0], ['child', 1], ['grand', 2]]);
  assert.deepEqual(visibleLineage(rows, new Set(['root'])).map((r) => r.id), ['root']);
  assert.deepEqual(visibleLineage(rows, new Set(['child'])).map((r) => r.id), ['root', 'child']);
});

test('invalid cycles remain finite and every workspace is drawn once', () => {
  const rows = workspaceLineage([ws('a', 'p', 'b'), ws('b', 'p', 'a'), ws('c', 'p', 'b'), ws('self', 'p', 'self')]);
  assert.deepEqual(rows.map((r) => r.id).sort(), ['a', 'b', 'c', 'self']);
  assert.equal(new Set(rows.map((r) => r.id)).size, 4);
  assert.deepEqual(parentCandidates([ws('a', 'p', 'b'), ws('b', 'p', 'a')], 'a'), []);
});
