import test from 'node:test';
import assert from 'node:assert/strict';
import { featurePage, flush } from './support/feature-harness.mjs';

const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};

async function copyPage(t, text = 'copy this exact toast') {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const p = await featurePage();
  const selections = [];
  p.document.createRange = () => ({
    selectNodeContents(node) { this.node = node; },
  });
  p.context.getSelection = () => ({
    removeAllRanges() {},
    addRange(range) { selections.push(range.node); },
  });
  const pending = [];
  p.context.navigator.clipboard.writeText = text => {
    p.calls.clipboard.push(text);
    const operation = deferred();
    pending.push(operation);
    return operation.promise;
  };
  const toast = p.ui.toast(text, 'warn', { ms: 30000 });
  const button = toast.querySelector('.toast-copy');
  button.title = button.getAttribute('title'); // inert DOM: reflect the initial title property like a browser.
  return { p, pending, selections, toast, button };
}

for (const latest of ['success', 'failure']) test(`an older clipboard result cannot replace the latest ${latest} feedback`, async t => {
  const { p, pending, selections, button } = await copyPage(t);
  button.click();
  button.click();
  assert.equal(pending.length, 2);
  assert.deepEqual(p.calls.clipboard, ['copy this exact toast', 'copy this exact toast']);

  if (latest === 'success') pending[1].resolve(); else pending[1].reject(new Error('latest denied'));
  await flush();
  const expected = latest === 'success' ? '已复制' : '复制失败，已选中全文，按 ⌘C 复制';
  assert.equal(button.title, expected);
  const latestTimer = button._said;
  const selectionCount = selections.length;

  if (latest === 'success') pending[0].reject(new Error('older denied')); else pending[0].resolve();
  await flush();
  assert.equal(button.title, expected, 'the older completion must be retired');
  assert.equal(button._said, latestTimer, 'the older completion must not replace the latest reset timer');
  assert.equal(selections.length, selectionCount, 'an older result must not change the current selection');
});

for (const outcome of ['success', 'failure']) test(`a ${outcome} completion after toast close has no detached UI or selection write`, async t => {
  const { pending, selections, toast, button } = await copyPage(t);
  button.click();
  toast.querySelector('.toast-close').click();
  assert.equal(toast.isConnected, false);
  if (outcome === 'success') pending[0].resolve(); else pending[0].reject(new Error('closed view denied'));
  await flush();
  assert.equal(button.title, '复制全文');
  assert.equal(button.getAttribute('aria-label'), '复制全文');
  assert.equal(button._said, undefined);
  assert.deepEqual(selections, []);
});

test('a previous reset cannot clear feedback while the latest copy is pending', async t => {
  const { pending, button } = await copyPage(t);
  button.click();
  pending[0].resolve();
  await flush();
  assert.equal(button.title, '已复制');
  t.mock.timers.tick(1000);

  button.click();
  t.mock.timers.tick(1000);
  assert.equal(button.title, '已复制', 'the previous deadline must not reset during the latest write');
  pending[1].reject(new Error('latest denied'));
  await flush();
  assert.equal(button.title, '复制失败，已选中全文，按 ⌘C 复制');
  t.mock.timers.tick(1999);
  assert.equal(button.title, '复制失败，已选中全文，按 ⌘C 复制');
  t.mock.timers.tick(1);
  assert.equal(button.title, '复制全文');
  assert.equal(button._said, null);
});

test('a late rejection from another visible row preserves the newer selection and honest feedback', async t => {
  const { p, pending, selections, button: aButton } = await copyPage(t, 'row A');
  const b = p.ui.toast('row B', 'warn', { ms: 30000 });
  const bButton = b.querySelector('.toast-copy');
  bButton.title = bButton.getAttribute('title');
  const aBody = p.document.querySelectorAll('.toast-text').find(node => node.textContent === 'row A');
  const bBody = b.querySelector('.toast-text');

  aButton.focus(); aButton.click(); bButton.focus(); bButton.click();
  assert.deepEqual(p.calls.clipboard, ['row A', 'row B']);
  pending[1].reject(new Error('newer row denied'));
  await flush();
  assert.equal(selections.at(-1), bBody);
  const newestTimer = bButton._said;
  pending[0].reject(new Error('older row denied'));
  await flush();

  assert.equal(selections.at(-1)?.textContent, 'row B', 'older row rejection must not replace the latest user copy selection');
  assert.deepEqual(selections, [bBody]);
  assert.equal(p.document.activeElement, bButton);
  assert.equal(aButton.title, '复制失败，请手动选中');
  assert.equal(bButton.title, '复制失败，已选中全文，按 ⌘C 复制');
  assert.equal(bButton._said, newestTimer);
  t.mock.timers.tick(2000);
  assert.equal(aButton.title, '复制全文');
  assert.equal(bButton.title, '复制全文');
  assert.equal(selections.at(-1), bBody);
});
