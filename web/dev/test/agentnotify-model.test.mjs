// node --test web/dev/test/ - FT18-01: the three levels as menu rows.
import test from 'node:test';
import assert from 'node:assert/strict';
import { levelMenuItems, followLabel } from '../../js/agentnotify-model.js';

const rows = (opts) => levelMenuItems({ onPick: () => {}, ...opts }).slice(1);

test('an Agent menu checks its own level and names what "follow" follows', () => {
  for (const [own, ws, checked, follow] of [
    ['', '', '跟随全局', '跟随全局'],
    ['', 'needs', '跟随工作区（只在需要我时通知）', '跟随工作区（只在需要我时通知）'],
    ['all', 'needs', '做完也通知我', '跟随工作区（只在需要我时通知）'],
  ]) {
    const r = rows({ own, wsLevel: ws });
    assert.deepEqual(r.map((x) => x.label), [follow, '做完也通知我', '只在需要我时通知']);
    assert.deepEqual(r.filter((x) => x.checked).map((x) => x.label), [checked]);
  }
  assert.equal(followLabel(''), '跟随全局');
});

test('a workspace menu offers the global switches, not itself, as follow', () => {
  assert.deepEqual(rows({ own: '', wsLevel: 'all', scope: 'workspace' }).map((x) => x.label), ['跟随全局', '做完也通知我', '只在需要我时通知']);
});

test('picking stores only a change', () => {
  const picks = [];
  const items = levelMenuItems({ own: 'all', onPick: (v) => picks.push(v) }).slice(1);
  for (const it of items) it.onClick();
  assert.deepEqual(picks, ['', 'needs']);
});
