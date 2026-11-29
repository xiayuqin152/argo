import test from 'node:test';
import assert from 'node:assert/strict';
import { effectRow, riskyTip, askRiskClass } from '../../js/effects-model.js';

test('a drawer row names what the command did, who ran it and whether it failed', () => {
  const r = effectRow({ at: '2026-01-01T08:05:00', kind: 'destructive', what: '强制推送', text: 'git push -f', name: 'reviewer', failed: true }, new Date('2026-01-01T10:00:00'));
  assert.equal(r.kind, 'destructive');
  assert.equal(r.time, '08:05');
  assert.equal(effectRow({ at: '2025-12-31T23:59:00' }, new Date('2026-01-01T10:00:00')).time, '昨天 23:59');
  assert.deepEqual([r.what, r.text, r.who, r.failed], ['强制推送', 'git push -f', 'reviewer', true]);
  assert.equal(effectRow({ kind: 'bogus' }).kind, 'external');
});

test('the sidebar tooltip lists at most the latest three destructive commands', () => {
  assert.equal(riskyTip([]), '');
  assert.equal(riskyTip(undefined), '');
  const tip = riskyTip(['a', 'b', 'c', 'd'].map((t, i) => ({ kind: 'destructive', what: '递归删除', text: 'rm -rf ' + t, failed: i === 1 })));
  const lines = tip.split('\n');
  assert.equal(lines[0], '不可逆操作（最近 3 条）');
  assert.equal(lines.length, 4);
  assert.match(lines[2], /递归删除（失败） · rm -rf b$/);
  assert.ok(!tip.includes('rm -rf d'));
});

test('only a permission request with a known risk is marked', () => {
  assert.equal(askRiskClass({ kind: 'permission', risk: 'destructive' }), 'risk-destructive');
  assert.equal(askRiskClass({ kind: 'permission', risk: 'external' }), 'risk-external');
  assert.equal(askRiskClass({ kind: 'permission', risk: '' }), '');
  assert.equal(askRiskClass({ kind: 'question', risk: 'destructive' }), '');
  assert.equal(askRiskClass(null), '');
});
