import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, settle } from '../team-workspace-fixture.mjs';

const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);

test('member detail heading shows the execution ID with a labelled copy button', async () => {
  const f = await teamFixture();
  const p = f.createPane({ memberId: 'task:fixture-0' });
  await settle(); await settle();
  const heading = byKey(p, 'team-selection').querySelector('.team-detail-heading');
  const text = heading.querySelector('.team-detail-id-text');
  const button = heading.querySelector('.team-id-copy');
  assert.equal(text.textContent, 'fixture-0');
  assert.equal(button.tagName, 'button');
  assert.equal(button.getAttribute('type'), 'button');
  assert.equal(button.getAttribute('title'), '复制执行 ID');
  assert.equal(button.getAttribute('aria-label'), '复制执行 ID fixture-0');
  p.dispose();
});

test('the copy button writes the exact execution ID and toasts the result', async () => {
  const f = await teamFixture();
  const p = f.createPane({ memberId: 'task:fixture-1' });
  await settle(); await settle();
  const copies = [];
  f.context.navigator.clipboard = { writeText: async (text) => { copies.push(text); } };
  const button = p.body.querySelector('.team-id-copy');
  await f.dispatch(button, 'click');
  await settle();
  assert.deepEqual(copies, ['fixture-1']);
  assert.deepEqual(f.calls.filter((c) => c[0] === 'toast'), [['toast', '已复制执行 ID：fixture-1']]);
  p.dispose();
});

test('a clipboard refusal surfaces the existing failure toast instead of throwing', async () => {
  const f = await teamFixture();
  const p = f.createPane({ memberId: 'task:fixture-2' });
  await settle(); await settle();
  f.context.navigator.clipboard = { writeText: async () => { throw new Error('NotAllowedError'); } };
  await f.dispatch(p.body.querySelector('.team-id-copy'), 'click');
  await settle();
  assert.deepEqual(f.calls.filter((c) => c[0] === 'toast').at(-1), ['toast', '复制失败：浏览器不允许访问剪贴板', 'err']);
  p.dispose();
});

test('the lead view carries no execution-id copy control', async () => {
  const f = await teamFixture();
  const p = f.createPane();
  await settle(); await settle();
  p.back();
  await settle(); await settle();
  assert.equal(p.selected, null);
  assert.equal(p.body.querySelector('.team-id-copy'), null);
  p.dispose();
});
