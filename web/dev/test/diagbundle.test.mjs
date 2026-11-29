import test from 'node:test';
import assert from 'node:assert/strict';
import { RANGES, DEFAULT_RANGE, route, bundlePath, fileName } from '../../js/diagbundle-model.js';

test('each palette entry: shell with the capability, old shell, plain browser', () => {
  assert.equal(route({ inShell: true, shellHas: true }), 'shell');
  assert.equal(route({ inShell: true, shellHas: false }), 'upgrade');
  assert.equal(route({ inShell: false, shellHas: true }), 'download');
});

test('ranges are Go durations and the default is offered', () => {
  assert.ok(RANGES.some(([v]) => v === DEFAULT_RANGE));
  for (const [v] of RANGES) assert.match(v, /^\d+[mh]$/);
  assert.equal(bundlePath('30m'), '/api/diag/bundle?since=30m');
  assert.equal(bundlePath('2026-11-06T01:00:00+08:00'), '/api/diag/bundle?since=2026-11-06T01%3A00%3A00%2B08%3A00');
});

test('download name comes from Argo, never a path', () => {
  const now = new Date(2026, 10, 6, 2, 3, 4);
  assert.equal(fileName('attachment; filename="argo-diag-dev-20261106-020304.zip"', now), 'argo-diag-dev-20261106-020304.zip');
  for (const bad of [null, '', 'attachment; filename="../x.zip"', 'attachment; filename="a\\b.zip"']) {
    assert.equal(fileName(bad, now), 'argo-diag-20261106-020304.zip', String(bad));
  }
});
