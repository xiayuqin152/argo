import test from 'node:test';
import assert from 'node:assert/strict';
import { sanitizeTabs, sanitizeGroups, paneTabs, groupLabel, activityFrom } from '../../js/browser-model.js';

test('each top-level browser tab displays only its own pages, including agent-owned pages', () => {
  const tabs = sanitizeTabs([
    { id: 't1', ws: 'w', group: 'b1', owner: 'agent:r1', title: 'One' },
    { id: 't2', ws: 'w', group: 'b1', owner: 'agent:r1', title: 'Two' },
    { id: 't3', ws: 'w', group: 'b2', owner: 'agent:r2' },
    { id: 't4', ws: 'w', group: 'b3', owner: 'user' },
  ], 'w');
  assert.deepEqual(paneTabs(tabs, 'b1').map((t) => t.id), ['t1', 't2']);
  assert.deepEqual(paneTabs(tabs, 'b2').map((t) => t.id), ['t3']);
  assert.deepEqual(paneTabs(tabs, 'b3').map((t) => t.id), ['t4']);
  assert.deepEqual(paneTabs(tabs, 'deleted'), []);
});

test('saved browser name and session binding survive directory updates and JSON reload', () => {
  const groups = sanitizeGroups([
    { id: 'b1', ws: 'w', name: '我的任务', session: 'w/run/r1', terminal: 'term1', current: 't2' },
    { id: 'b2', ws: 'other' }, { id: 'b1', ws: 'w', name: 'duplicate' },
  ], 'w');
  assert.equal(groups.length, 1);
  const restored = sanitizeGroups(JSON.parse(JSON.stringify(groups)), 'w')[0];
  assert.equal(restored.session, 'w/run/r1');
  assert.equal(restored.terminal, 'term1');
  assert.equal(restored.current, 't2');
  for (const title of ['Page one', 'Page two', 'Updated title']) assert.equal(groupLabel(restored, { title }), '我的任务');
  assert.equal(groupLabel({ ...restored, name: '' }, { title: 'Current page' }, 'stale local name'), 'Current page');
  assert.equal(groupLabel(null, null, 'Blank browser'), 'Blank browser');
});

test('manual terminal activity carries the group and never aliases another session', () => {
  const a = activityFrom({ type: 'browserActivity', run: '', terminal: 'term1', session: 'w/terminal/term1', group: 'b1', tab: 't1' }, 10);
  const b = activityFrom({ type: 'browserActivity', run: '', terminal: 'term2', session: 'w/terminal/term2', group: 'b2', tab: 't2' }, 20);
  assert.equal(a.terminal, 'term1');
  assert.equal(a.group, 'b1');
  assert.notEqual(a.session, b.session);
  assert.equal(activityFrom({ type: 'browserActivity', run: '', terminal: '' }), null);
});

test('activity for a tab opened for a ui url link carries its claim token, other activity has none', () => {
  const claimed = activityFrom({ type: 'browserActivity', run: 'r1', terminal: 'term1', session: 'w/run/r1', group: 'b1', tab: 't4', op: 'open', claim: 'c0123' }, 10);
  assert.equal(claimed.claim, 'c0123');
  assert.equal(claimed.group, 'b1');
  assert.equal(claimed.tab, 't4');
  assert.equal(activityFrom({ type: 'browserActivity', run: 'r1', group: 'b1', tab: 't4', op: 'use' }, 10).claim, '');
  assert.equal(activityFrom({ type: 'browserActivity', run: 'r1', group: 'b1', tab: 't4', claim: 7 }, 10).claim, '', 'a token is a string');
});

test('a tab carries the Agent runs the user handed it to; anything else is dropped', () => {
  const [t] = sanitizeTabs([{ id: 't1', ws: 'w', url: 'https://a/', owner: 'user', grantedRuns: ['run-1', 7, '', 'run-2', null] }], 'w');
  assert.deepEqual([...t.grantedRuns], ['run-1', 'run-2']);
  assert.equal(sanitizeTabs([{ id: 't2', ws: 'w', grantedRuns: 'run-1' }], 'w')[0].grantedRuns.length, 0);
  assert.equal(sanitizeTabs([{ id: 't3', ws: 'w' }], 'w')[0].grantedRuns.length, 0);
});
