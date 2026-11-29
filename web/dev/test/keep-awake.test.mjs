// Multi-host keep-awake decisions, device-control merging and native status.
// node --test web/dev/test/keep-awake.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { keepAwakePageState, keepAwakeRequested, createKeepAwakePublisher, keepAwakeState, keepAwakeHint, keepAwakeStatusText } from '../../js/keep-awake-model.js';
import { ControlActivity, BROWSER_CONTROL_LINGER_MS } from '../../js/control-activity-model.js';

const hosts = [
  { id: 'host-a', online: true },
  { id: 'host-b', online: true },
  { id: 'host-off', online: false },
];
const cards = {
  'host-a': [[{ run: 'a1', state: 'done' }], [{ run: 'a2', state: 'waiting' }]],
  'host-b': [[{ run: 'b1', state: 'working' }]],
  'host-off': [[{ run: 'off1', state: 'working' }]],
};
// Each host has its own workspace lists; ids may collide across hosts without
// changing the answer.
const lists = (id) => cards[id] || [];

test('auto counts working on any online host, never waiting/done or an offline cache', () => {
  assert.deepEqual(keepAwakePageState(hosts, lists), { online: true, working: true, phone: false, browser: false });
  assert.equal(keepAwakeRequested('auto', keepAwakePageState(hosts, lists)), true);
  assert.equal(keepAwakeRequested('off', keepAwakePageState(hosts, lists)), false);

  const onlyLocal = new Map(Object.entries(cards));
  onlyLocal.set('host-b', [[{ run: 'b1', state: 'waiting' }]]);
  const readOnlyLocal = (id) => onlyLocal.get(id) || [];
  const waiting = keepAwakePageState(hosts, readOnlyLocal);
  assert.deepEqual(waiting, { online: true, working: false, phone: false, browser: false });
  assert.equal(keepAwakeRequested('auto', waiting), false, 'waiting for an answer releases');
  assert.equal(keepAwakeRequested('on', waiting), true, 'always does not depend on cards');

  const offline = keepAwakePageState([{ id: 'host-off', online: false }], lists, { phone: true, browser: true });
  assert.deepEqual(offline, { online: false, working: false, phone: false, browser: false });
  assert.equal(keepAwakeRequested('auto', offline), false);
  assert.equal(keepAwakeRequested('on', offline), false, 'even always releases when every host is down');
});

test('one host going idle does not release while another host still works', () => {
  const changing = new Map(Object.entries(cards));
  const read = (id) => changing.get(id) || [];
  assert.equal(keepAwakeRequested('auto', keepAwakePageState(hosts, read)), true);
  changing.set('host-a', [[{ run: 'a1', state: 'working' }]]);
  changing.set('host-b', [[{ run: 'b1', state: 'done' }]]);
  assert.equal(keepAwakeRequested('auto', keepAwakePageState(hosts, read)), true);
  changing.set('host-a', [[{ run: 'a1', state: 'done' }]]);
  assert.equal(keepAwakeRequested('auto', keepAwakePageState(hosts, read)), false);
});

test('auto merges phone and browser control with Agent work and releases each independently', () => {
  const idle = new Map(Object.entries(cards));
  idle.set('host-b', [[{ run: 'b1', state: 'waiting' }]]);
  const read = (id) => idle.get(id) || [];
  for (const control of [{ phone: true }, { browser: true }, { phone: true, browser: true }]) {
    const page = keepAwakePageState(hosts, read, control);
    assert.equal(keepAwakeRequested('auto', page), true, JSON.stringify(control));
    assert.equal(keepAwakeRequested('off', page), false, 'Off releases even while control continues');
    assert.equal(keepAwakeRequested('on', page), true);
  }
  const phone = keepAwakePageState(hosts, read, { phone: true, browser: true });
  assert.equal(phone.working, false);
  assert.equal(keepAwakeRequested('auto', keepAwakePageState(hosts, read, { browser: true })), true,
    'phone ending leaves browser control');
  assert.equal(keepAwakeRequested('auto', keepAwakePageState(hosts, read)), false,
    'the last control ending releases');
});

test('publisher dedups every fact and retries a failed native post', () => {
  let page = { online: true, working: false, phone: false, browser: false };
  const sent = [];
  let accepts = true;
  const publish = createKeepAwakePublisher(() => page, (message) => { if (accepts) sent.push(message); return accepts; });
  assert.equal(publish(), true);
  assert.equal(publish(), false);
  page = { online: true, working: false, phone: true, browser: false };
  assert.equal(publish(), true);
  assert.equal(publish(), false);
  page = { online: true, working: true, phone: true, browser: true };
  assert.equal(publish(), true);
  accepts = false;
  page = { online: false, working: false, phone: false, browser: false };
  assert.equal(publish(), false);
  accepts = true;
  assert.equal(publish(), true, 'the failed transition is retried');
  assert.deepEqual(sent, [
    { type: 'keepAwake', online: true, working: false, phone: false, browser: false },
    { type: 'keepAwake', online: true, working: false, phone: true, browser: false },
    { type: 'keepAwake', online: true, working: true, phone: true, browser: true },
    { type: 'keepAwake', online: false, working: false, phone: false, browser: false },
  ]);
});

test('control activity pairs phone commands, tracks takeover and expires browser recency', () => {
  const c = new ControlActivity();
  assert.equal(c.noteMac({ type: 'macActivity', id: 1, run: 'r1', op: 'phone.tap' }, 100), true);
  assert.equal(c.noteMac({ type: 'macActivity', id: 1, run: 'r1', op: 'phone.tap' }, 100), false, 'duplicate start');
  assert.deepEqual(c.state(100), { phone: true, browser: false });
  assert.equal(c.noteMac({ type: 'phoneControl', active: true }), true);
  assert.equal(c.noteMac({ type: 'macActivity', id: 1, done: true, op: 'phone.tap' }, 200), true);
  assert.deepEqual(c.state(200), { phone: true, browser: false }, 'user takeover remains after Agent done');
  assert.equal(c.noteMac({ type: 'macActivity', id: 1, done: true, op: 'phone.tap' }, 200), false);
  assert.equal(c.resetPhone(), true);
  assert.deepEqual(c.state(200), { phone: false, browser: false });
  assert.equal(c.resetPhone(), false);

  assert.equal(c.noteBrowser({ type: 'browserActivity', run: 'r1', op: 'click' }, 1000), true);
  assert.deepEqual(c.state(1000 + BROWSER_CONTROL_LINGER_MS - 1), { phone: false, browser: true });
  assert.equal(c.nextExpiry(1000), 1000 + BROWSER_CONTROL_LINGER_MS);
  assert.equal(c.expire(1000 + BROWSER_CONTROL_LINGER_MS - 1), false);
  assert.equal(c.expire(1000 + BROWSER_CONTROL_LINGER_MS), true);
  assert.deepEqual(c.state(1000 + BROWSER_CONTROL_LINGER_MS), { phone: false, browser: false });
  assert.equal(c.noteBrowser({ type: 'browserActivity', run: 'r1', op: 'ask-user' }, 2000), false,
    'waiting for user help is not browser automation');
  c.setBrowserTakeover(true);
  c.noteBrowser({ type: 'browserActivity', run: 'r1', op: 'snapshot' }, 3000);
  assert.equal(c.expire(3000 + BROWSER_CONTROL_LINGER_MS), false, 'takeover has no timer expiry');
  assert.deepEqual(c.state(3000 + BROWSER_CONTROL_LINGER_MS), { phone: false, browser: true });
  assert.equal(c.resetBrowser(), true);
  assert.deepEqual(c.state(3000 + BROWSER_CONTROL_LINGER_MS), { phone: false, browser: false });
});

test('native status is strict and the hint describes control, display and lid policy', () => {
  for (const native of [{}, { keepAwake: null }, { keepAwake: { mode: 'yes', active: false } },
    { keepAwake: { mode: 'auto', active: 'true' } }, { keepAwake: { active: true } }]) {
    assert.equal(keepAwakeState(native), null, JSON.stringify(native));
  }
  for (const mode of ['auto', 'on', 'off']) {
    assert.deepEqual(keepAwakeState({ keepAwake: { mode, active: true, reason: 'Agent 正在工作', extra: 1 } }),
      { mode, active: true, reason: 'Agent 正在工作' });
    assert.match(keepAwakeHint({ mode, active: true }), /现在：保持唤醒中/);
    assert.match(keepAwakeHint({ mode, active: false }), /显示器可照常关闭/);
    assert.match(keepAwakeHint({ mode, active: false }), /合上笔记本盖子且没有外接显示器/);
  }
  assert.match(keepAwakeHint({ mode: 'auto', active: false }), /手机或 Argo 内置浏览器/);
  assert.match(keepAwakeHint({ mode: 'auto', active: false }), /5 分钟/);
  assert.match(keepAwakeHint({ mode: 'on', active: false }), /始终保持唤醒/);
  assert.match(keepAwakeHint({ mode: 'off', active: false }), /不阻止 Mac/);
  assert.equal(keepAwakeStatusText({ reason: 'Agent 正在操控浏览器' }),
    'Agent 正在操控浏览器，已阻止睡眠（屏幕可熄灭）');
  assert.equal(keepAwakeStatusText({ reason: 'Agent 正在工作、Agent 正在操控手机' }),
    'Agent 正在工作、Agent 正在操控手机，已阻止睡眠（屏幕可熄灭）');
});
