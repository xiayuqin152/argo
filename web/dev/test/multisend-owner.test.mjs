import test from 'node:test';
import assert from 'node:assert/strict';
import { createMultisendPage } from './support/multisend-page.mjs';

const recall = (pane, all = true) => pane.addon.keydown({ key: 'ArrowUp', altKey: all, preventDefault() {} });
const base = { hostID: 'host-a', run: 'run-a', terminal: 'term-a', other: 'other-a' };

test('late accepted/unknown receipts stay in the sending host after switching away and returning', async () => {
  const f = createMultisendPage(), a = f.mount(base);
  a.pick('other-a');
  const send = f.start(a, 'synthetic A-only draft');
  await f.waitForPosts(2);
  f.dispose(a); f.switchHost('host-b');
  const b = f.mount({ hostID: 'host-b', run: 'run-b', terminal: 'term-b' });
  f.accept(0); f.accept(1, 'unknown');
  await send.done;
  assert.deepEqual([...f.history('host-a').keys()], ['run-a', 'other-a']);
  assert.equal(f.history('host-b').size, 0);
  assert.equal(recall(b), false, 'host B cannot recall the old host text');
  assert.equal(b.ta.value, '');
  const returned = f.mount(base);
  assert.equal(recall(returned), true);
  assert.equal(returned.ta.value, 'synthetic A-only draft');
  assert.deepEqual([...returned.addon.targets()], ['run-a'], 'background completion resets only its original selection');
  await send.retry();
  assert.equal(f.posts.length, 2, 'accepted and unknown targets are retained through the return, never re-enqueued');
  assert.deepEqual(f.posts.map(x => [x.hostID, x.run]), [['host-a', 'run-a'], ['host-a', 'other-a']]);
});

test('a receipt arriving after A to B to A keeps the same composer owner and run history', async () => {
  const f = createMultisendPage(), a = f.mount(base);
  a.pick('other-a');
  const send = f.start(a, 'synthetic return-before-receipt');
  await f.waitForPosts(2);
  f.dispose(a); f.switchHost('host-b');
  const returned = f.mount(base);
  assert.equal(send.currentSendOwner(), true, 'production state is retained on a same-owner rebind');
  f.accept(0); f.accept(1, 'unknown'); await send.done;
  assert.equal(f.history('host-a').size, 2); assert.equal(f.history('host-b').size, 0);
  assert.deepEqual([...returned.addon.targets()], ['run-a']);
});

test('normal same-host multi-send resets to self and offers its original group once', async () => {
  const f = createMultisendPage(), a = f.mount(base);
  a.pick('other-a'); const send = f.start(a);
  await f.waitForPosts(2); f.accept(0); f.accept(1, 'unknown'); await send.done;
  // Inspect the button label without consuming targets(), which ends the offer.
  assert.match(a.root.querySelector('.ms-to').textContent, /多发/);
  a.ta.value = 'synthetic next draft';
  assert.equal(a.addon.keydown({ key: 'Enter', altKey: true, preventDefault() {} }), true);
  assert.deepEqual([...a.addon.targets()], ['run-a', 'other-a']);
  assert.equal(a.addon.keydown({ key: 'Enter', altKey: true, preventDefault() {} }), false);
  assert.deepEqual(f.sends, ['auto']);
});

test('equal terminal/run IDs on different hosts have independent choices and restore on a normal switch', () => {
  const f = createMultisendPage();
  const a = f.mount({ hostID: 'host-a', run: 'same-run', terminal: 'same-term', other: 'other-a' });
  a.pick('other-a');
  const b = f.mount({ hostID: 'host-b', run: 'same-run', terminal: 'same-term', other: 'other-b' });
  assert.deepEqual([...b.addon.targets()], ['same-run']);
  b.pick('other-b');
  assert.deepEqual([...f.mount({ hostID: 'host-a', run: 'same-run', terminal: 'same-term', other: 'other-a' }).addon.targets()], ['same-run', 'other-a']);
  assert.deepEqual([...f.mount({ hostID: 'host-b', run: 'same-run', terminal: 'same-term', other: 'other-b' }).addon.targets()], ['same-run', 'other-b']);
});

test('same terminal rebound to another run or workspace defaults to its new own target', () => {
  const f = createMultisendPage(), a = f.mount(base);
  a.pick('other-a');
  const rebuilt = f.mount(base);
  assert.deepEqual([...rebuilt.addon.targets()], ['run-a', 'other-a']);
  const replacement = f.mount({ ...base, run: 'replacement-run' });
  assert.deepEqual([...replacement.addon.targets()], ['replacement-run']);
  replacement.pick('other-a');
  const otherWorkspace = f.mount({ ...base, run: 'replacement-run', ws: 'other-workspace' });
  assert.deepEqual([...otherWorkspace.addon.targets()], ['replacement-run']);
});

test('late completion for equal bare IDs resets A without changing the current B selection', async () => {
  const f = createMultisendPage();
  const a = f.mount({ hostID: 'host-a', run: 'same-run', terminal: 'same-term', other: 'other-a' });
  a.pick('other-a'); const send = f.start(a);
  await f.waitForPosts(2); f.dispose(a);
  const b = f.mount({ hostID: 'host-b', run: 'same-run', terminal: 'same-term', other: 'other-b' });
  assert.deepEqual([...b.addon.targets()], ['same-run']); b.pick('other-b');
  f.accept(0); f.accept(1, 'unknown'); await send.done;
  assert.deepEqual([...b.addon.targets()], ['same-run', 'other-b']);
  assert.equal(f.history('host-b').size, 0);
  assert.deepEqual([...f.mount({ hostID: 'host-a', run: 'same-run', terminal: 'same-term', other: 'other-a' }).addon.targets()], ['same-run']);
});

test('permanent close or a new run owner rejects a late receipt through the production owner guard', async t => {
  for (const change of ['closed', 'new-run']) await t.test(change, async () => {
    const f = createMultisendPage(), a = f.mount(base), send = f.start(a);
    await f.waitForPosts(1);
    if (change === 'closed') { f.dispose(a, true); f.switchHost('host-b'); }
    else f.mount({ ...base, run: 'replacement-run' });
    assert.equal(send.currentSendOwner(), false);
    f.accept(0, 'unknown'); await send.done;
    assert.equal(f.history('host-a').size, 0); assert.equal(f.history('host-b').size, 0);
  });
});

test('mixed native results retry only the failed target with the original attempt after a host return', async () => {
  const f = createMultisendPage(), a = f.mount({ ...base, others: ['unknown-run', 'failed-run'] });
  a.pick('unknown-run'); a.pick('failed-run');
  const send = f.start(a, 'identical synthetic body');
  await f.waitForPosts(3);
  f.accept(0); f.accept(1, 'unknown'); f.refuse(2); await send.done;
  assert.deepEqual([...send.attempt.done.keys()], ['run-a', 'unknown-run']);
  f.switchHost('host-b'); f.switchHost('host-a');
  const retry = send.retry(); await f.waitForPosts(4);
  assert.equal(f.posts[3].run, 'failed-run');
  assert.equal(f.posts[3].attempt, f.posts[2].attempt);
  f.accept(3); await retry;
  assert.deepEqual(f.posts.map(x => x.run), ['run-a', 'unknown-run', 'failed-run', 'failed-run']);
  assert.deepEqual([...f.history('host-a').keys()].sort(), ['failed-run', 'run-a', 'unknown-run']);
  assert.equal(f.history('host-b').size, 0);
  assert.match(f.views.find(x => x.kind === 'failed').state, /接收结果未知.*1 个失败/);
});

test('history identity learned before sending is captured only for the trusted host owner', async () => {
  const f = createMultisendPage(); f.setIdentity('host-a', null);
  const a = f.mount(base);
  f.setIdentity('host-a', 'trusted-a');
  const send = f.start(a); await f.waitForPosts(1);
  f.dispose(a); f.switchHost('host-b'); f.accept(0, 'unknown'); await send.done;
  assert.equal(f.history('trusted-a').get('run-a')[0].text, 'synthetic draft');
  assert.equal(f.history('host-b').size, 0);
});

test('history identity can arrive with health during the request while the same owner is focused', async () => {
  const f = createMultisendPage(); f.setIdentity('host-a', null);
  const a = f.mount(base), send = f.start(a); await f.waitForPosts(1);
  f.setIdentity('host-a', 'trusted-a'); f.accept(0); await send.done;
  assert.equal(f.history('trusted-a').get('run-a')[0].text, 'synthetic draft');
});

test('an unresolved sender history identity never falls back to another focused host on receipt', async () => {
  const f = createMultisendPage(); f.setIdentity('host-a', null);
  const a = f.mount(base), send = f.start(a); await f.waitForPosts(1);
  f.dispose(a); f.switchHost('host-b'); f.accept(0, 'unknown'); await send.done;
  assert.equal(f.history('host-b').size, 0);
  assert.equal(f.storage.length, 0, 'no trusted identity was known for the sender');
});
