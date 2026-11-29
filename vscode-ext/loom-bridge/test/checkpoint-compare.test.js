'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const { normalizeTarget, specParams } = require('../review-model');

test('page refs review preserves the two selected snapshots instead of their common ancestor', () => {
  for (const [base, head] of [['snapshot-A', 'snapshot-B'], ['snapshot-A^2', 'snapshot-B^2']]) {
    const spec = specParams(normalizeTarget({ type: 'review', mode: 'refs', base, head }));
    assert.deepEqual(spec, { kind: 'refs', base, head, mode: 'direct' });
  }
  assert.equal(normalizeTarget({ kind: 'refs', base: 'a', head: 'b', mode: 'merge-base' }).mode, 'merge-base');
  assert.equal(normalizeTarget({ mode: 'branch', base: 'main' }).mode, undefined);
});
