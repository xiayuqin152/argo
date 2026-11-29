import test from 'node:test';
import assert from 'node:assert/strict';
import { MacActivity, badgeText, LINGER_MS } from '../../js/macactivity-model.js';

const start = (id, run, op) => ({ type: 'macActivity', id, run, op, target: 'x', at: 't' });
const done = (id, run, op) => ({ ...start(id, run, op), done: true, ok: true });

test('PM-03: a run is busy from start to done of each paired call, plus a short hold', () => {
  const s = new MacActivity();
  const t0 = 1_000_000;
  assert.equal(s.busy('r1', t0), null);
  assert.equal(s.apply(start(1, 'r1', 'phone.tap'), t0), true);
  assert.deepEqual(s.busy('r1', t0), { mac: false, phone: true });
  assert.equal(s.apply(start(2, 'r1', 'click'), t0), true);
  assert.deepEqual(s.busy('r1', t0), { mac: true, phone: true });
  assert.equal(s.busy('r2', t0), null);
  assert.equal(s.apply(done(1, 'r1', 'phone.tap'), t0 + 100), true);
  assert.deepEqual(s.busy('r1', t0 + 100), { mac: true, phone: true }, 'the phone part holds a moment');
  assert.deepEqual(s.busy('r1', t0 + 100 + LINGER_MS), { mac: true, phone: false });
  assert.equal(s.apply(done(2, 'r1', 'click'), t0 + 200), true);
  assert.deepEqual(s.busy('r1', t0 + 300), { mac: true, phone: true }, 'both ended inside one hold');
  assert.equal(s.nextExpiry(t0 + 300), t0 + 100 + LINGER_MS, 'phone and Mac expire independently');
  assert.equal(s.busy('r1', t0 + 200 + LINGER_MS), null, 'the badge goes away once the operation ended');
  assert.deepEqual([...s.runs(t0 + 200 + LINGER_MS)], []);
  assert.equal(s.nextExpiry(t0 + 200 + LINGER_MS), 0);
  assert.equal(LINGER_MS, 30_000, 'keep the badge across the Agent thinking between commands');
});

test('Mac and phone badges survive thinking gaps, a long call, and repeated ends', () => {
  const s = new MacActivity();
  const at = 1_000_000;
  for (const [id, op] of [[1, 'click'], [2, 'phone.tap']]) {
    s.apply(start(id, 'r1', op), at);
    s.apply(done(id, 'r1', op), at + 100);
  }
  assert.deepEqual(s.busy('r1', at + 20_000), { mac: true, phone: true });
  s.apply(start(3, 'r1', 'click'), at + 20_000);
  s.apply(done(3, 'r1', 'click'), at + 20_100);
  assert.deepEqual(s.busy('r1', at + 31_000), { mac: true, phone: false }, 'Mac calls do not renew the phone badge');
  assert.equal(s.apply(done(3, 'r1', 'click'), at + 45_000), false);
  assert.equal(s.nextExpiry(at + 31_000), at + 50_100);
  s.apply(start(4, 'r1', 'phone.swipe'), at + 45_000);
  assert.deepEqual(s.busy('r1', at + 100_000), { mac: false, phone: true }, 'an active command never expires');
  s.apply(done(4, 'r1', 'phone.swipe'), at + 100_000);
  assert.equal(s.busy('r1', at + 130_000), null);
  assert.equal(s.nextExpiry(at + 130_000), 0);
  s.apply(start(5, 'r1', 'click'), at + 140_000);
  s.apply(done(5, 'r1', 'click'), at + 140_000);
  assert.equal(s.reset(), true);
  assert.equal(s.busy('r1', at + 140_001), null, 'disconnect clears the indicator immediately');
});

test('PM-03: the Mac echo, repeats, calls without a run and stray ends change nothing', () => {
  const s = new MacActivity();
  assert.equal(s.apply({ type: 'macActivity', run: 'r1', op: 'click' }), false, 'the Mac app echoes a call without id');
  assert.equal(s.apply(start(0, 'r1', 'click')), false);
  assert.equal(s.apply(start(3, '', 'device.status')), false, 'argo probe / the user\'s own CLI');
  assert.equal(s.apply({ type: 'host', connected: true }), false);
  assert.equal(s.apply(done(9, 'r1', 'click')), false);
  assert.equal(s.apply(start(4, 'r1', 'click')), true);
  assert.equal(s.apply(start(4, 'r1', 'click')), false, 'a snapshot repeat');
  assert.deepEqual([...s.runs()], ['r1']);
  assert.equal(s.reset(), true, 'a new socket resends what still runs');
  assert.equal(s.busy('r1'), null);
  assert.equal(s.reset(), false);
});

test('PM-03: badge text', () => {
  assert.deepEqual(badgeText({ mac: false, phone: true }), { text: '手机', label: '正在用手机' });
  assert.deepEqual(badgeText({ mac: true, phone: false }), { text: 'Mac', label: '正在用 Mac' });
  assert.deepEqual(badgeText({ mac: true, phone: true }), { text: 'Mac·手机', label: '正在用 Mac 和手机' });
});
