import test from 'node:test';
import assert from 'node:assert/strict';
import { featurePage, flush } from './support/feature-harness.mjs';

const view = (p, id, compact = true) => p.errorView({ message: '报告格式错误', detail: `raw-${id}` }, '', null,
  { compact, copyDetail: `raw-${id}` });
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};

for (const compact of [false, true]) for (const fail of [false, true]) {
  test(`morphed ${compact ? 'compact' : 'collapsed'} copy shows ${fail ? 'rejection' : 'success'} on the clicked button`, async t => {
    t.mock.timers.enable({ apis: ['setTimeout'] });
    const p = await featurePage({ clipboardError: fail ? new Error('denied') : null });
    const root = p.document.createElement('div');
    p.document.body.append(root);
    root.append(view(p, 'alpha', compact));
    const retained = root.querySelector('.err-copy');
    const next = view(p, 'beta', compact), detached = next.querySelector('.err-copy');
    p.util.morph(root, [next]);
    assert.equal(root.querySelector('.err-copy'), retained);
    assert.equal(retained.isConnected, true);
    assert.equal(detached.isConnected, false);

    retained.click(); await flush();
    assert.deepEqual(p.calls.clipboard, ['报告格式错误\n\nraw-beta']);
    const expected = fail ? '复制失败，请手动选中' : '已复制';
    assert.equal(retained.textContent, expected);
    assert.equal(detached.textContent, '复制');
    t.mock.timers.tick(1499);
    assert.equal(retained.textContent, expected);
    t.mock.timers.tick(1);
    assert.equal(retained.textContent, '复制');
    assert.equal(retained._copyReset, null);
    assert.equal(detached.textContent, '复制');
  });
}

test('a copy after morph clears the retained button previous feedback timer', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const p = await featurePage();
  const root = p.document.createElement('div');
  p.document.body.append(root);
  root.append(view(p, 'alpha'));
  const retained = root.querySelector('.err-copy');
  retained.click(); await flush();
  assert.equal(retained.textContent, '已复制');
  t.mock.timers.tick(1000);

  p.util.morph(root, [view(p, 'beta')]);
  assert.equal(root.querySelector('.err-copy'), retained);
  p.context.navigator.clipboard.writeText = async text => { p.calls.clipboard.push(text); throw new Error('denied'); };
  retained.click(); await flush();
  assert.deepEqual(p.calls.clipboard, ['报告格式错误\n\nraw-alpha', '报告格式错误\n\nraw-beta']);
  assert.equal(retained.textContent, '复制失败，请手动选中');
  t.mock.timers.tick(500);
  assert.equal(retained.textContent, '复制失败，请手动选中', 'the first copy deadline was cleared');
  t.mock.timers.tick(999);
  assert.equal(retained.textContent, '复制失败，请手动选中');
  t.mock.timers.tick(1);
  assert.equal(retained.textContent, '复制');
  assert.equal(retained._copyReset, null);
});

test('copy captures currentTarget before await and never writes feedback into a replacement view', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const p = await featurePage();
  const root = p.document.createElement('div');
  p.document.body.append(root);
  root.append(view(p, 'alpha'));
  const retained = root.querySelector('.err-copy');
  p.util.morph(root, [view(p, 'beta')]);
  let resolve;
  p.context.navigator.clipboard.writeText = text => {
    p.calls.clipboard.push(text);
    return new Promise(yes => { resolve = yes; });
  };
  const event = p.dispatch(retained, 'click');
  event.currentTarget = null; // Browser dispatch clears this before the promise settles.
  root.replaceChildren(view(p, 'gamma'));
  const replacement = root.querySelector('.err-copy');
  resolve(); await flush();
  assert.deepEqual(p.calls.clipboard, ['报告格式错误\n\nraw-beta']);
  assert.equal(retained.isConnected, false);
  assert.equal(retained.textContent, '已复制');
  assert.equal(replacement.textContent, '复制');
  t.mock.timers.tick(1500);
  assert.equal(retained.textContent, '复制');
  assert.equal(retained._copyReset, null);
  assert.equal(replacement.textContent, '复制');
});

for (const sameExecution of [false, true]) for (const oldFails of [false, true]) {
  test(`latest copy intent ignores a late ${oldFails ? 'rejection' : 'success'} after ${sameExecution ? 'same' : 'new'} execution morph`, async t => {
    t.mock.timers.enable({ apis: ['setTimeout'] });
    const p = await featurePage();
    const root = p.document.createElement('div');
    p.document.body.append(root);
    root.append(view(p, 'alpha'));
    const retained = root.querySelector('.err-copy'), pending = [];
    p.context.navigator.clipboard.writeText = text => {
      p.calls.clipboard.push(text);
      const operation = deferred(); pending.push(operation); return operation.promise;
    };
    const event = p.dispatch(retained, 'click'); event.currentTarget = null;
    const nextID = sameExecution ? 'alpha' : 'beta';
    const next = view(p, nextID), detached = next.querySelector('.err-copy');
    p.util.morph(root, [next]);
    assert.equal(root.querySelector('.err-copy'), retained);
    retained.click();
    if (oldFails) pending[1].resolve(); else pending[1].reject(new Error('latest clipboard denied'));
    await flush();
    const expected = oldFails ? '已复制' : '复制失败，请手动选中';
    assert.equal(retained.textContent, expected);
    const latestTimer = retained._copyReset;
    t.mock.timers.tick(1000);
    if (oldFails) pending[0].reject(new Error('old clipboard denied')); else pending[0].resolve();
    await flush();
    assert.deepEqual(p.calls.clipboard, ['报告格式错误\n\nraw-alpha', `报告格式错误\n\nraw-${nextID}`]);
    assert.equal(retained.textContent, expected, 'late completion cannot replace the latest feedback');
    assert.equal(retained._copyReset, latestTimer, 'late completion cannot replace the latest timer');
    assert.equal(detached.textContent, '复制');
    t.mock.timers.tick(499);
    assert.equal(retained.textContent, expected);
    t.mock.timers.tick(1);
    assert.equal(retained.textContent, '复制');
    assert.equal(retained._copyReset, null);
    t.mock.timers.tick(1000);
    assert.equal(retained.textContent, '复制');
    assert.equal(retained._copyReset, null);
  });
}

test('latest copy intent ignores an old reset callback while pending and after failure', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const p = await featurePage();
  const root = p.document.createElement('div');
  p.document.body.append(root);
  root.append(view(p, 'alpha'));
  const retained = root.querySelector('.err-copy');
  const schedule = p.context.setTimeout;
  let reset;
  p.context.setTimeout = (fn, ms) => { reset = fn; return schedule(fn, ms); };
  retained.click(); await flush();
  const staleReset = reset;
  t.mock.timers.tick(1000);
  const pending = deferred();
  p.context.navigator.clipboard.writeText = text => { p.calls.clipboard.push(text); return pending.promise; };
  retained.click();
  assert.equal(retained._copyReset, null);
  staleReset(); // A callback already queued before cancellation still belongs to alpha.
  assert.equal(retained.textContent, '已复制');
  assert.equal(retained._copyReset, null);
  pending.reject(new Error('latest clipboard denied')); await flush();
  const latestTimer = retained._copyReset;
  assert.equal(retained.textContent, '复制失败，请手动选中');
  staleReset();
  assert.equal(retained.textContent, '复制失败，请手动选中');
  assert.equal(retained._copyReset, latestTimer);
  assert.deepEqual(p.calls.clipboard, ['报告格式错误\n\nraw-alpha', '报告格式错误\n\nraw-alpha']);
  t.mock.timers.tick(1499);
  assert.equal(retained.textContent, '复制失败，请手动选中');
  t.mock.timers.tick(1);
  assert.equal(retained.textContent, '复制');
  assert.equal(retained._copyReset, null);
});
