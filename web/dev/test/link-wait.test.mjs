// FT37-01: a whole message sent while the Mac shell reports the link as
// unknown waits for it (at most LINK_WAIT_MS) instead of failing at once, can
// be cancelled, and carries its attempt id for loomd's duplicate check.
// node --test web/dev/test/link-wait.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';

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
