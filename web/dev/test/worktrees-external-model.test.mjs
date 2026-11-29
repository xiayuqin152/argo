// External worktree model decisions (2026-11-10): state labels, the per-state
// action set, counts/summary and search. Pure functions only.
import test from 'node:test';
import assert from 'node:assert/strict';
import * as EM from '../../js/worktrees-external-model.js';

const ext = (over = {}) => ({
  path: '/scan/wt', repo: '/other-repo', repoName: 'other-repo', branch: 'feat',
  scanRoot: '/scan', state: EM.STATE_HIDDEN, missing: false, ...over,
});

test('state labels follow hidden/shown/adopted/missing', () => {
  assert.equal(EM.stateLabel(ext()), '隐藏');
  assert.equal(EM.stateLabel(ext({ state: EM.STATE_SHOWN })), '已显示');
  assert.equal(EM.stateLabel(ext({ state: EM.STATE_ADOPTED })), '已接管');
  assert.equal(EM.stateLabel(ext({ state: EM.STATE_ADOPTED, missing: true })), '目录已失效');
  assert.equal(EM.isHidden(ext()), true);
  assert.equal(EM.isAdopted(ext({ state: EM.STATE_ADOPTED })), true);
});

test('actions match the visibility state and never batch-delete', () => {
  const ids = (e) => EM.extActions(e).map((a) => a.id);
  assert.deepEqual(ids(ext()), ['shown', 'adopted']);
  assert.deepEqual(ids(ext({ state: EM.STATE_SHOWN })), ['adopted', 'hidden']);
  // Adopted offers a release (back to shown), not a delete.
  assert.deepEqual(ids(ext({ state: EM.STATE_ADOPTED })), ['shown', 'hidden']);
  // A missing checkout can only be forgotten.
  assert.deepEqual(ids(ext({ missing: true })), ['hidden']);
  // Every action id is a valid API state verb, forwarded with no translation.
  for (const a of EM.extActions(ext({ state: EM.STATE_SHOWN }))) {
    assert.ok([EM.STATE_HIDDEN, EM.STATE_SHOWN, EM.STATE_ADOPTED].includes(a.id));
  }
});

test('counts and summary break the states down', () => {
  const list = [
    ext(),
    ext({ path: '/s', state: EM.STATE_SHOWN }),
    ext({ path: '/a', state: EM.STATE_ADOPTED }),
    ext({ path: '/m', missing: true }),
  ];
  assert.deepEqual(EM.extCounts(list), { total: 4, hidden: 1, shown: 1, adopted: 1, missing: 1 });
  const summary = EM.extSummary(list, ['/scan']);
  assert.match(summary, /发现 4 个/);
  assert.match(summary, /隐藏 1/);
  assert.match(summary, /已接管 1/);
  assert.match(summary, /扫描根 1 个/);
  assert.match(EM.extSummary([], []), /还没有扫描根/);
});

test('search ANDs every term over repo, path, branch and scan root', () => {
  const list = [
    ext({ path: '/scan/alpha', repoName: 'orders', branch: 'feat/x' }),
    ext({ path: '/scan/beta', repoName: 'billing', branch: 'hotfix' }),
  ];
  assert.equal(EM.searchExternal(list, 'orders').length, 1);
  assert.equal(EM.searchExternal(list, 'alpha feat').length, 1);
  assert.equal(EM.searchExternal(list, 'orders hotfix').length, 0);
  assert.equal(EM.searchExternal(list, '').length, 2);
});

test('visibleExternalPaths keeps only the view-only roots', () => {
  const set = EM.visibleExternalPaths([
    { path: '/a', external: true },
    { path: '/b', external: false },
    { path: '/c', external: true },
  ]);
  assert.deepEqual([...set].sort(), ['/a', '/c']);
});
