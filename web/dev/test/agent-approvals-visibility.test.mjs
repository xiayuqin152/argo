import test from 'node:test';
import assert from 'node:assert/strict';
import { approvalHarness, pending, flush, deferred } from './approval-harness.mjs';

test('an empty approval snapshot after reconnect settles a card closed while offline', async () => {
  const h = approvalHarness([pending()]);
  h.page.sock().up();
  h.page.frame('agent-approvals', '', pending());
  await flush();
  assert.equal(h.pendingCards().length, 1);

  h.page.sock().down();
  h.setItems([]); // The decision happened on another client while this feed was down.
  h.page.sock().up(); // approvalFeed.Open sends no item for an empty pending snapshot.
  await flush();

  assert.equal(h.pendingCards().length, 0);
  assert.equal(h.emitted.at(-1).snapshot, 2);
  assert.equal(h.emitted.at(-1).items[0].status, 'rejected', 'the exact receipt also reaches chat subscribers');
});

test('a still-pending approval recreates a disconnected toast without duplicating it', async () => {
  const h = approvalHarness([pending()]);
  h.page.sock().up();
  h.page.frame('agent-approvals', '', pending());
  await flush();
  h.pendingCards()[0].remove(); // The one-hour Toast timer expired; the request is still pending.

  h.page.sock().down();
  h.page.sock().up();
  h.page.frame('agent-approvals', '', pending()); // The feed repeats its current pending item.
  await flush();

  assert.equal(h.pendingCards().length, 1);
  assert.notEqual(h.pendingCards()[0].body, undefined);
});

test('a feed decision made after a refresh started wins over its older list response', async () => {
  const h = approvalHarness([pending()]);
  h.page.sock().up();
  h.page.frame('agent-approvals', '', pending());
  await flush();
  assert.equal(h.pendingCards().length, 1);

  const old = deferred();
  h.setRead(() => old.promise);
  h.page.sock().down();
  h.page.sock().up();
  assert.equal(h.reads(), 2, 'the reconnect starts an authoritative list read');
  h.page.frame('agent-approvals', '', { ...pending(), status: 'rejected' });
  old.resolve({ items: [pending()] });
  await flush();

  assert.equal(h.pendingCards().length, 0);
});

test('an older pending list cannot block a newer empty list after overlapping reconnects', async () => {
  const h = approvalHarness([pending()]);
  h.page.sock().up();
  await flush();
  assert.equal(h.pendingCards().length, 1);
  assert.equal(h.page.approvalSnapshotVersion('self'), 1);

  const first = deferred(), second = deferred();
  let reads = 0;
  h.setRead(() => ++reads === 1 ? first.promise : second.promise);
  h.page.sock().down(); h.page.sock().up();
  h.page.sock().down(); h.page.sock().up();
  assert.equal(reads, 2);
  assert.equal(h.page.approvalSnapshotVersion('self'), 3);
  first.resolve({ items: [pending()] });
  await flush();
  h.setItems([]);
  second.resolve({ items: [] });
  await flush();

  assert.equal(h.pendingCards().length, 0);
});

test('a late event from the previous host never recreates its card in the current host', async () => {
  const h = approvalHarness([pending()]);
  h.page.sock().up();
  const previousSocket = h.page.sock(), previousSub = h.page.subOf('agent-approvals', '');
  h.page.frame('agent-approvals', '', pending());
  await flush();
  assert.equal(h.pendingCards().length, 1);

  h.setItems([]);
  h.setActive({ hostID: 'other' });
  h.page.bus.emit('host', 'other');
  h.page.sock().up();
  await flush();
  assert.equal(h.pendingCards().length, 0);
  previousSocket.receive({ src: 'agent-approvals', ws: '', sub: previousSub, data: pending() });

  assert.equal(h.pendingCards().length, 0);
});

test('a superseded refresh failure after a host round-trip cannot overwrite the current snapshot', async () => {
  const previous = deferred(), current = deferred();
  const h = approvalHarness([]);
  let reads = 0;
  h.setRead((client) => client.hostID === 'self'
    ? (++reads === 1 ? previous.promise : current.promise)
    : Promise.resolve({ items: [] }));
  h.page.sock().up();

  h.setActive({ hostID: 'other' });
  h.page.bus.emit('host', 'other');
  h.page.sock().up();
  await flush();
  h.setActive({ hostID: 'self' });
  h.page.bus.emit('host', 'self');
  current.resolve({ items: [] });
  await flush();
  assert.equal(h.emitted.at(-1).snapshot, 2);

  previous.reject(Error('cancelled old request'));
  await flush();
  assert.deepEqual(h.errors, []);
  assert.equal(h.emitted.at(-1).snapshot, 2);
});
