// FT37-01: a whole message sent while the Mac shell reports the link as
// unknown waits for it (at most LINK_WAIT_MS) instead of failing at once, can
// be cancelled, and carries its attempt id for loomd's duplicate check.
// node --test web/dev/test/link-wait.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { bus } from '../../js/util.js';
import { activeHostID, setActiveHost, setHostDirectory } from '../../js/host-client.js';

const listeners = [];
globalThis.window = { addEventListener: (ev, fn) => { if (ev === 'loom:native') listeners.push(fn); }, loomNative: {} };
globalThis.document = { visibilityState: 'visible', addEventListener() {} };
const native = (detail) => { for (const fn of listeners) fn({ detail }); };
const fetches = [];
globalThis.fetch = async (path, init) => {
  fetches.push({ method: init?.method, path, attempt: init?.headers?.['X-Loom-Attempt'] });
  return { ok: true, status: 200, text: async () => '{"delivered":true}', body: null };
};

const link = await import('../../js/link.js');
const { api, LINK_WRITE_REFUSED, LINK_WAIT_EXPIRED } = await import('../../js/api.js');
link.initLink();
const tick = (ms = 0) => new Promise((r) => setTimeout(r, ms));

test('the wait matches the Mac panel and ids fit Argo\'s pattern', () => {
  assert.equal(link.LINK_WAIT_MS, 20_000);
  const ids = new Set(Array.from({ length: 50 }, () => link.newAttemptID()));
  assert.equal(ids.size, 50);
  for (const id of ids) assert.match(id, /^[A-Za-z0-9_-]{8,64}$/); // internal/server/attempts.go attemptPattern
});

test('unknown link: the message waits, then goes out once with its attempt id', async () => {
  native({ type: 'connection', state: 'unknown', attempt: 1, max: 3 });
  const before = fetches.length;
  const sent = api.enqueue('run-1', { text: 'x', submit: true }, { attempt: 'attempt-0001', waitLink: 5000 });
  await tick(30);
  assert.equal(fetches.length, before, 'nothing goes out while the link is unknown');
  native({ type: 'connection', state: 'live' });
  assert.deepEqual(await sent, { delivered: true });
  assert.deepEqual(fetches.slice(before), [{ method: 'POST', path: '/api/agents/run-1/queue?bounded=1', attempt: 'attempt-0001' }]);
});

test('unknown link: timeout, cancel and the old immediate refusal', async (t) => {
  for (const tc of [
    { name: 'link never comes back', opts: { waitLink: 30 }, want: LINK_WAIT_EXPIRED },
    { name: 'user cancels', opts: { waitLink: 5000, cancel: true }, want: '已取消，没有发送' },
    { name: 'a write that does not wait', opts: {}, want: LINK_WRITE_REFUSED },
  ]) {
    await t.test(tc.name, async () => {
      native({ type: 'connection', state: 'unknown', attempt: 1, max: 3 });
      const ctl = new AbortController();
      const before = fetches.length;
      const sent = api.enqueue('run-1', { text: 'x' }, { ...tc.opts, signal: ctl.signal, attempt: 'attempt-0002' });
      if (tc.opts.cancel) { await tick(10); ctl.abort(); }
      await assert.rejects(sent, (e) => e.message === tc.want);
      assert.equal(fetches.length, before, 'nothing was sent');
    });
  }
  native({ type: 'connection', state: 'live' });
});

test('image program writes forward an explicit attempt to the existing HTTP header', async () => {
  native({ type: 'connection', state: 'live' });
  const before = fetches.length;
  await api.terminalWrite('shell', '/uploads/one.png ', { attempt: 'image-paste-0001' });
  await api.terminalWrite('shell', 'independent ordinary write');
  assert.deepEqual(fetches.slice(before), [
    { method: 'POST', path: '/api/terminals/shell/input', attempt: 'image-paste-0001' },
    { method: 'POST', path: '/api/terminals/shell/input', attempt: undefined },
  ]);
});

test('a no-argument focused list wait is retired on host switch; an explicit background wait stays pinned', async () => {
  const previous = activeHostID(), A = 'host-a', B = 'host-b';
  setHostDirectory([{ id: A, kind: 'local' }, { id: B, kind: 'local' }]);
  native({ type: 'connection', hostID: A, state: 'unknown', attempt: 1, max: 3 });
  let backgroundSettled = false, focusedSettled = false;
  const background = link.waitForLinkLive(A).then(() => { backgroundSettled = true; });
  let focused = Promise.resolve();
  try {
    setActiveHost(B);
    bus.emit('host', B);
    await tick();
    assert.equal(backgroundSettled, false, 'an unrelated focus change does not release a background host wait');

    native({ type: 'connection', hostID: B, state: 'unknown', attempt: 1, max: 3 });
    const linkListeners = bus.m.get('link')?.size || 0, hostListeners = bus.m.get('host')?.size || 0;
    focused = link.waitForLinkLive().then(() => { focusedSettled = true; });
    assert.equal(bus.m.get('link')?.size || 0, linkListeners + 1);

    // main.js commits setActiveHost(new), emits host, then bumps wsListSeq. The
    // old list loader's wait must settle so its stale sequence can return and
    // release the bus listener even if B never recovers or is removed.
    setActiveHost(A);
    bus.emit('host', A);
    await tick();
    assert.equal(focusedSettled, true, 'leaving the focused host retires its stale list-loader wait');
    assert.equal(backgroundSettled, false, 'the explicit background host wait remains pinned');
    assert.equal(bus.m.get('link')?.size || 0, linkListeners, 'the retired link listener is removed');
    assert.equal(bus.m.get('host')?.size || 0, hostListeners, 'the retired host listener is removed');
  } finally {
    native({ type: 'connection', hostID: A, state: 'live' });
    native({ type: 'connection', hostID: B, state: 'live' });
    await Promise.all([background, focused]);
    setActiveHost(previous);
    setHostDirectory([]);
  }
});

test('an explicit wait stays pinned beside a no-argument list wait on the same host', async () => {
  const previous = activeHostID(), A = 'host-a', B = 'host-b';
  setHostDirectory([{ id: A, kind: 'local' }, { id: B, kind: 'local' }]);
  setActiveHost(A);
  native({ type: 'connection', hostID: A, state: 'unknown', attempt: 1, max: 3 });
  const linkListeners = bus.m.get('link')?.size || 0, hostListeners = bus.m.get('host')?.size || 0;
  let listSettled = false, explicitSettled = false;
  const list = link.waitForLinkLive().then(() => { listSettled = true; });
  const explicit = link.waitForLinkLive(A).then(() => { explicitSettled = true; });
  try {
    setActiveHost(B);
    bus.emit('host', B);
    await tick();
    assert.equal(listSettled, true, 'the no-argument list wait follows focus away from A');
    assert.equal(explicitSettled, false, 'the explicit A consumer stays bound even while A was focused');

    native({ type: 'connection', hostID: B, state: 'unknown', attempt: 1, max: 3 });
    native({ type: 'connection', hostID: B, state: 'live' });
    await tick();
    assert.equal(explicitSettled, false, 'another host\'s recovery does not wake the explicit A consumer');
    assert.equal(bus.m.get('link')?.size || 0, linkListeners + 1, 'only the explicit link listener remains');
    assert.equal(bus.m.get('host')?.size || 0, hostListeners, 'the explicit consumer never subscribes to focus');

    native({ type: 'connection', hostID: A, state: 'live' });
    await explicit;
    assert.equal(explicitSettled, true, 'A\'s own live event releases the explicit consumer');
    assert.equal(bus.m.get('link')?.size || 0, linkListeners, 'normal recovery removes the explicit link listener');
    assert.equal(bus.m.get('host')?.size || 0, hostListeners, 'normal recovery leaves no host listener');
  } finally {
    native({ type: 'connection', hostID: A, state: 'live' });
    native({ type: 'connection', hostID: B, state: 'live' });
    await Promise.all([list, explicit]);
    setActiveHost(previous);
    setHostDirectory([]);
  }
});
