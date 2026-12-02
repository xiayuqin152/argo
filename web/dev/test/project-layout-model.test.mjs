import test from 'node:test';
import assert from 'node:assert/strict';
import { orderedProjects, pinnedItems, moveID } from '../../js/project-layout-model.js';

const workspaces = [{ id: 'w1', projectId: 'p1' }, { id: 'w2', projectId: 'p2' }, { id: 'w3', projectId: 'p3' }];

test('Pinned follows saved order, filters stale IDs and never duplicates/counts a Workspace twice', () => {
  const pins = pinnedItems(workspaces, ['w3', 'w1', 'w3', 'missing', 'w2']);
  assert.deepEqual(pins.map((w) => w.id), ['w3', 'w1', 'w2']);
  assert.equal(new Set(pins.map((w) => w.id)).size, pins.length);
  assert.equal(workspaces.length, 3, 'the original Project membership list is unchanged');
  assert.deepEqual(pinnedItems(workspaces, []), []);
});

test('keyboard/menu ordering moves exactly one position and honors boundaries', () => {
  assert.deepEqual(moveID(['w1', 'w2', 'w3'], 'w2', -1), ['w2', 'w1', 'w3']);
  assert.deepEqual(moveID(['w1', 'w2', 'w3'], 'w2', 1), ['w1', 'w3', 'w2']);
  assert.deepEqual(moveID(['w1', 'w2'], 'w1', -1), ['w1', 'w2']);
  assert.deepEqual(moveID(['w1', 'w2'], 'w2', 1), ['w1', 'w2']);
  assert.deepEqual(moveID(['w1'], 'missing', 1), ['w1']);
});

test('orderedProjects follows saved group order and appends ungrouped projects in catalog order', () => {
  const projects = ['p1', 'p2', 'p3', 'p4', 'p5'].map((id) => ({ id, name: `Project ${id}` }));
  const groups = [
    { id: 'saved-first', collapsed: true, projectIds: ['p4', 'p2'] },
    { id: 'saved-second', projectIds: ['p3'] },
  ];
  const ordered = orderedProjects(projects, groups);
  assert.deepEqual(ordered.map((p) => p.id), ['p4', 'p2', 'p3', 'p1', 'p5']);
  assert.strictEqual(ordered[0], projects[3], 'rows use the loaded Project, not a saved ID or group copy');
  assert.deepEqual(orderedProjects(projects).map((p) => p.id), ['p1', 'p2', 'p3', 'p4', 'p5'],
    'without saved groups, including another host, the catalog order stays intact');
});

test('orderedProjects filters stale and duplicate references without mutating the saved layout', () => {
  const projects = [{ id: 'p4' }, { id: 'p1' }, { id: 'p2' }, { id: 'p3' }];
  const groups = [
    { id: 'g1', projectIds: ['p2', 'not-loaded', 'p2', 'p1'] },
    // The first saved group with an ID owns it; p4 remains an ungrouped tail row.
    { id: 'g1', projectIds: ['p4'] },
    { id: 'g2', projectIds: ['p1', 'p3', 'not-loaded'] },
    null, { id: '', projectIds: ['p4'] }, { id: 'empty' },
  ];
  const before = JSON.stringify({ projects, groups });
  const ordered = orderedProjects(projects, groups);
  assert.deepEqual(ordered.map((p) => p.id), ['p2', 'p1', 'p3', 'p4']);
  assert.equal(JSON.stringify({ projects, groups }), before, 'neither the catalog nor the saved groups are written');
  assert.notStrictEqual(ordered, projects);
  assert.deepEqual(orderedProjects(projects, [null, { id: 'empty' }, { id: 'stale', projectIds: ['not-loaded'] }]).map((p) => p.id),
    ['p4', 'p1', 'p2', 'p3'], 'groups with no usable member reference leave the catalog order unchanged');
});

test('orderedProjects places pinned projects first in saved pin order before groups and ungrouped tail', () => {
  const projects = ['p1', 'p2', 'p3', 'p4', 'p5'].map((id) => ({ id, name: `Project ${id}` }));
  const groups = [{ id: 'g1', projectIds: ['p4', 'p2', 'p5'] }];
  const ordered = orderedProjects(projects, groups, ['p5', 'p3', 'missing', 'p5']);
  assert.deepEqual(ordered.map((p) => p.id), ['p5', 'p3', 'p4', 'p2', 'p1']);
});
