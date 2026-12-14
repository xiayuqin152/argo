import test from 'node:test';
import assert from 'node:assert/strict';
import { CHAT_RECEIPT_LIMIT, reconcileChatReceipts } from '../../js/agent-chat-model.js';

const identity = { run: 'synthetic-run', engine: 'claude', session: 'synthetic-session' };
const source = 'synthetic-source';
const options = claimed => ({ identity, source, claimed, now: 1_000_000, working: true });
const receipt = (id, text, boundaryOffset = 0, extra = {}) => ({
  id, text, kind: 'native-accepted', status: 'accepted', boundaryOffset,
  context: { identity, source }, ...extra,
});
const row = (text, offset, id, extra = {}) => ({ type: 'message', role: 'user', text, offset, id, ...extra });
const imageReceipt = (id, offset) => receipt(id, `请用 Read查看图片：@/tmp/${id}.png`, offset, {
  draft: '', attachments: [{ label: `${id}.png`, title: `/tmp/${id}.png` }],
});
const imageRow = offset => row('', offset, `native-image-${offset}`, { images: [{ index: 0, type: 'image/png' }] });

function seededClaims() {
  const claimed = new Map();
  for (let i = 0; i < 24; i++) claimed.set(`${i}:native-${i}`, '');
  claimed.set('2:native-2#img', 0);
  claimed.set('event:3:native-event', '');
  claimed.set('metadata', { retain: true });
  claimed.set('event:unknown:native', '');
  claimed.set('event:12', '');
  return claimed;
}

test('10k continuous deliveries reclaim claimed rows without an idle full-map scan', () => {
  const claimed = new Map();
  for (let i = 0; i < 10_000; i++) {
    const text = `synthetic message ${i} with a stable payload`;
    const result = reconcileChatReceipts([receipt(`receipt-${i}`, text, i)], [row(text, i, `native-${i}`)], options(claimed));
    assert.equal(result.remaining.length, 0);
  }
  assert.ok(claimed.size <= CHAT_RECEIPT_LIMIT, `retained ${claimed.size} keys after 10k deliveries`);
  assert.equal(Object.getOwnPropertySymbols(claimed).length, 0, 'external maps carry no retention metadata');
  const retained = claimed.size;
  const idle = reconcileChatReceipts([], [], options(claimed));
  assert.equal(idle.changed, false);
  assert.equal(claimed.size, retained, 'an empty call cannot clear replay protection');
});

test('same-boundary replay, duplicate text and out-of-order delivery keep their claiming contract', () => {
  const claimed = new Map();
  const first = receipt('first', 'same synthetic text', 100);
  const second = receipt('second', 'same synthetic text', 100);
  const firstEcho = row('same synthetic text', 100, 'native-1');
  let result = reconcileChatReceipts([first, second], [firstEcho], options(claimed));
  assert.deepEqual(result.remaining.map(it => it.id), ['second']);
  for (let i = 0; i < 19; i++) claimed.set(`${i}:old-${i}`, '');
  result = reconcileChatReceipts(result.remaining, [firstEcho], options(claimed));
  assert.equal(result.changed, false);
  assert.deepEqual(result.remaining.map(it => it.id), ['second']);
  assert.equal(claimed.has('100:native-1'), true, 'an equal boundary must retain replay protection');
  for (let i = 0; i < 19; i++) assert.equal(claimed.has(`${i}:old-${i}`), false);
  result = reconcileChatReceipts(result.remaining, [row('same synthetic text', 101, 'native-2')], options(claimed));
  assert.equal(result.remaining.length, 0);

  const concurrent = new Map();
  const old = receipt('old', 'old synthetic request', 200);
  const newer = receipt('new', 'new synthetic request', 201);
  result = reconcileChatReceipts([old, newer], [row('new synthetic request', 201, 'native-new')], options(concurrent));
  assert.deepEqual(result.remaining.map(it => it.id), ['old']);
  result = reconcileChatReceipts(result.remaining, [row('old synthetic request', 200, 'native-old')], options(concurrent));
  assert.equal(result.remaining.length, 0);
  assert.equal(concurrent.size, 2);
});

test('an unresolved send without a reliable boundary blocks all reclamation', () => {
  const variants = [
    { kind: 'sending', status: undefined },
    { kind: 'queued', status: 'queued', queueDelivered: false },
    { kind: 'unknown', status: 'unknown', unknown: true },
  ];
  for (const variant of variants) {
    const claimed = seededClaims();
    const before = [...claimed.keys()];
    const pending = receipt(variant.kind, 'unresolved', 0, variant);
    delete pending.boundaryOffset;
    assert.equal(Object.hasOwn(pending, 'boundaryOffset'), false);
    const result = reconcileChatReceipts([pending], [], options(claimed));
    assert.equal(result.remaining.length, 1);
    assert.deepEqual([...claimed.keys()], before, variant.kind);
  }

  const idle = seededClaims();
  const idleBefore = [...idle.keys()];
  reconcileChatReceipts([], [], options(idle));
  assert.deepEqual([...idle.keys()], idleBefore);
});

test('the oldest related in-flight boundary is a strict reclamation floor', () => {
  for (const variant of [
    { kind: 'sending', status: undefined },
    { kind: 'queued', status: 'queued', queueDelivered: false },
  ]) {
    const claimed = seededClaims();
    const older = receipt('older', 'older', 12, variant);
    const newer = receipt('newer', 'newer', 30, { kind: 'delivered', status: 'delivered' });
    reconcileChatReceipts([older, newer], [], options(claimed));
    for (let i = 0; i < 24; i++) assert.equal(claimed.has(`${i}:native-${i}`), i >= 12, `${variant.kind} offset ${i}`);
    assert.equal(claimed.has('2:native-2#img'), false);
    assert.equal(claimed.has('event:3:native-event'), false);
    assert.deepEqual(['metadata', 'event:unknown:native', 'event:12'].filter(key => claimed.has(key)),
      ['metadata', 'event:unknown:native', 'event:12']);
  }
});

test('image claim keys reclaim on growth while equal-boundary image replay stays consumed', () => {
  const replayClaims = new Map();
  const first = imageReceipt('first', 100), second = imageReceipt('second', 100);
  let result = reconcileChatReceipts([first, second], [imageRow(100)], options(replayClaims));
  assert.deepEqual(result.remaining.map(it => it.id), ['second']);
  result = reconcileChatReceipts(result.remaining, [imageRow(100)], options(replayClaims));
  assert.equal(result.changed, false);
  assert.deepEqual(result.remaining.map(it => it.id), ['second']);

  const claimed = new Map();
  for (let i = 0; i < 40; i++) {
    result = reconcileChatReceipts([imageReceipt(`image-${i}`, i)], [imageRow(i)], options(claimed));
    assert.equal(result.remaining.length, 0);
  }
  assert.ok(claimed.size <= CHAT_RECEIPT_LIMIT, `retained ${claimed.size} image keys`);
  const retained = claimed.size;
  reconcileChatReceipts([], [], options(claimed));
  assert.equal(claimed.size, retained);
});

test('geometric growth avoids repeated full scans behind an old pending boundary', () => {
  class TrackedMap extends Map {
    scans = 0;
    keys() { this.scans++; return super.keys(); }
  }
  const claimed = new TrackedMap();
  for (let i = 0; i < 100; i++) claimed.set(`${i}:native-${i}`, '');
  const pending = receipt('older', 'older', 0, { kind: 'sending', status: undefined });
  reconcileChatReceipts([pending], [], options(claimed));
  assert.equal(claimed.scans, 1);
  for (let i = 100; i < 200; i++) {
    claimed.set(`${i}:native-${i}`, '');
    reconcileChatReceipts([pending], [], options(claimed));
  }
  assert.equal(claimed.scans, 2, '100 new keys trigger one geometric scan, not one scan per twenty');
  assert.equal(claimed.size, 200, 'offset zero is equal to the old boundary and remains protected');
  reconcileChatReceipts([], [], options(claimed));
  assert.equal(claimed.scans, 2, 'an empty call neither scans nor releases the old floor');
  assert.equal(claimed.size, 200);
  reconcileChatReceipts([receipt('advanced', 'advanced', 200)], [], options(claimed));
  assert.equal(claimed.scans, 3, 'a trustworthy newer boundary releases the old map without more growth');
  assert.equal(claimed.size, 0);
});

test('event offset keys and compact slash replay remain protected at the same boundary', () => {
  const claimed = new Map();
  const first = receipt('compact-first', '/compact', 100);
  const second = receipt('compact-second', '/compact', 100);
  const compact = { type: 'event', role: 'system', name: 'compact', text: '已手动压缩上下文', offset: 100, id: 'compact-event' };
  let result = reconcileChatReceipts([first, second], [compact], options(claimed));
  assert.deepEqual(result.remaining.map(it => it.id), ['compact-second']);
  const key = 'event:100:compact-event';
  assert.equal(claimed.has(key), true);
  for (let i = 0; i < 19; i++) claimed.set(`${i}:old-${i}`, '');
  result = reconcileChatReceipts(result.remaining, [compact], options(claimed));
  assert.equal(result.changed, false, 'a replayed compact event cannot claim another send');
  assert.deepEqual(result.remaining.map(it => it.id), ['compact-second']);
  assert.equal(claimed.has(key), true, 'strictly older cleanup retains the equal-boundary event');
  for (let i = 0; i < 19; i++) assert.equal(claimed.has(`${i}:old-${i}`), false);
  assert.equal(Object.getOwnPropertySymbols(claimed).length, 0);
});

test('Bug 04 retention: strict residuals survive replay without cross-clearing whitespace-distinct receipts', () => {
  const claimed = new Map();
  const rSpace = receipt('r-space', "打印字符串 'A B'", 300, { kind: 'steered', status: 'steered' });
  const rCompact = receipt('r-compact', "打印字符串 'AB'", 300, { kind: 'steered', status: 'steered' });
  const echoAB = row("打印字符串 'AB'", 300, 'native-ab');

  // First poll: only 'AB' clears; 'A B' remains pending and echo is fully claimed.
  let res = reconcileChatReceipts([rSpace, rCompact], [echoAB], options(claimed));
  assert.equal(res.changed, true);
  assert.deepEqual(res.remaining.map((it) => it.id), ['r-space']);
  assert.equal(claimed.get('300:native-ab'), '');

  // Replay with same echo keeps 'A B' pending.
  res = reconcileChatReceipts(res.remaining, [echoAB], options(claimed));
  assert.equal(res.changed, false);
  assert.deepEqual(res.remaining.map((it) => it.id), ['r-space']);

  // Distinct echo with double space vs single space preserves strict tiering across replay.
  const rDouble = receipt('r-double', "打印字符串 'A  B'", 300);
  const echoSingle = row("打印字符串 'A B'", 301, 'native-single');
  res = reconcileChatReceipts([rDouble, ...res.remaining], [echoAB, echoSingle], options(claimed));
  assert.equal(res.changed, true);
  assert.deepEqual(res.remaining.map((it) => it.id), ['r-double']);

  // Merged echo retains strict NUL-separated residuals in claimed map across polls.
  const mergedClaimed = new Map();
  const m1 = receipt('m1', 'middle123', 400);
  const mStitch = receipt('m-stitch', 'aaaa bbbb', 400);
  const mLeft = receipt('m-left', 'aaaa', 400);
  const mergedRow = row('aaaa middle123 bbbb', 400, 'native-mid');
  let mRes = reconcileChatReceipts([m1, mStitch], [mergedRow], options(mergedClaimed));
  assert.deepEqual(mRes.remaining.map((it) => it.id), ['m-stitch']);
  assert.equal(mergedClaimed.get('400:native-mid'), 'aaaa\u0000bbbb');
  mRes = reconcileChatReceipts([mStitch, mLeft], [mergedRow], options(mergedClaimed));
  assert.deepEqual(mRes.remaining.map((it) => it.id), ['m-stitch']);
  assert.equal(mergedClaimed.get('400:native-mid'), 'bbbb');
});
