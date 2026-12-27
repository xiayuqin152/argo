import test from 'node:test';
import assert from 'node:assert/strict';
import { dispatchNotes } from '../../js/review-send.js';

const data = { ws: 'work', ids: ['n1','n2'], mode: 'fix', to: { run: 'run', terminal: 't' }, requestId: 'receipt' };
function fixture() {
  const calls = [];
  let current = true;
  const leave = () => { current = false; };
  const options = {
    valid: () => current,
    host: {
      sendReviewNotes: async body => { calls.push(['prepare', body]); return { text: 'review this' }; },
      confirmReviewSend: async body => { calls.push(['confirm', body]); },
    },
    send: async text => { calls.push(['deliver', text]); return { ok: true, delivered: true }; },
  };
  return { calls, options, leave };
}

test('record delivery only after the original Agent accepted the same note request', async () => {
  const { calls, options } = fixture();
  const pending = Promise.withResolvers();
  options.send = text => { calls.push(['deliver', text]); return pending.promise; };
  const request = dispatchNotes(data, options);
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(calls, [['prepare', { ...data, target: 'terminal' }], ['deliver', 'review this']]);
  pending.resolve({ ok: true, delivered: true });
  assert.equal(await request, '已发送给 Agent');
  assert.deepEqual(calls.at(-1), ['confirm', { ws: 'work', requestId: 'receipt' }]);
});
for (const phase of ['before', 'prepare', 'deliver']) {
  test('changing host, workspace or terminal at ' + phase + ' stops the remaining operations', async () => {
    const { calls, options, leave } = fixture();
    if (phase === 'before') leave();
    if (phase === 'prepare') options.host.sendReviewNotes = async () => { leave(); return { text: 'old' }; };
    if (phase === 'deliver') options.send = async () => { leave(); return { ok: true }; };
    await assert.rejects(dispatchNotes(data, options), /切换/);
    assert.deepEqual(calls.map(c => c[0]), phase === 'deliver' ? ['prepare'] : []);
  });
}
test('refused, ambiguous and paste-only writes are never confirmed or sent twice', async () => {
  for (const result of [{ ok: false, error: 'refused' }, { ok: true, unknown: true }, { ok: true, pasted: true }]) {
    const { calls, options } = fixture();
    options.send = async () => { calls.push(['deliver']); return result; };
    const request = dispatchNotes(data, options);
    if (result.pasted) assert.match(await request, /等待发送/);
    else await assert.rejects(request, /refused|未知/);
    assert.deepEqual(calls.map(c => c[0]), ['prepare','deliver']);
  }
});
test('confirmation errors distinguish a delivered instruction from a failed write', async () => {
  const { calls, options } = fixture();
  options.host.confirmReviewSend = async () => { throw new Error('offline'); };
  await assert.rejects(dispatchNotes(data, options), /已投递.*offline/);
  assert.deepEqual(calls.map(c => c[0]), ['prepare','deliver']);
});
