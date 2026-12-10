// agentText 的页面投递回执：先投递，后按 requestId 回复扩展。
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const filename = new URL('../../js/review.js', import.meta.url).pathname;
const original = fs.readFileSync(filename, 'utf8');
const source = original.replace(/^import .*$/gm, '').replace(/^export /gm, '');

function loadReview(deliverImpl, order) {
  const handlers = new Map();
  const sent = [];
  const errors = [];
  const noop = () => {};
  let currentHost = 'host-a';
  const app = {
    wsId: 'ws-a',
    terms: new Map([['t1', { agent: { run: 'run-1' }, alive: true }]]),
    agents: new Map(), profiles: [], ui: { ctx: 'root:/r' }, ws: { roots: [] },
  };
  const focusRef = () => ({ hostID: currentHost, wsID: app.wsId });
  const stillFocused = (ref) => !!ref && ref.hostID === currentHost && ref.wsID === app.wsId;
  const sandbox = {
    console, setTimeout, clearTimeout,
    document: { querySelector: () => null, querySelectorAll: () => [], head: { append: noop } },
    app, focusRef, stillFocused,
    storageSlot: (prefix, hostID, id = '') => (id === '' ? `${prefix}.${hostID}` : `${prefix}.${hostID}.${id}`),
    F: { resolveNoteTarget: () => ({ terminal: 't1' }) },
    deliver: (...args) => deliverImpl(...args),
    onBridge: (type, fn) => handlers.set(type, fn),
    sendBridge: (msg) => { order.push('bridge-result'); sent.push(msg); return true; },
    toastError: (prefix, err) => { order.push('toast-error'); errors.push({ prefix, err }); },
    bus: { on: noop, emit: noop },
    h: () => ({}), icon: noop, asset: noop,
    drawerExtras: [], drawerSections: [], endedExtras: [], paneChips: [],
    CAP: { editor: 'editor' },
  };
  // 其余导入只参与界面注册，本测试不触发那些界面动作。
  for (const line of original.match(/^import .*$/gm) || []) {
    const named = line.match(/\{([^}]+)\}/);
    if (named) {
      for (const part of named[1].split(',')) {
        const name = part.trim().split(/\s+as\s+/).at(-1);
        if (name && !(name in sandbox)) sandbox[name] = noop;
      }
    }
  }
  vm.runInNewContext(source, sandbox, { filename });
  return {
    handler: handlers.get('agentText'),
    sent,
    errors,
    setFocus: ({ hostID = currentHost, wsId = app.wsId } = {}) => { currentHost = hostID; app.wsId = wsId; },
  };
}

const message = {
  type: 'agentText', requestId: 'r1', context: 'root:/r', window: 'w1', folders: ['/r'],
  target: { run: 'run-1' }, text: 'File: /r/a.go',
};

test('agentTextResult is sent only after delivery finishes', async () => {
  const order = [];
  let finish;
  const { handler, sent, errors } = loadReview(() => {
    order.push('deliver-start');
    return new Promise((resolve) => {
      finish = () => { order.push('deliver-finish'); resolve({ ok: true }); };
    });
  }, order);
  const pending = handler(message);
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(order, ['deliver-start']);
  assert.equal(sent.length, 0, '投递未完成时不能提前回复成功');
  finish();
  await pending;
  assert.deepEqual(order, ['deliver-start', 'deliver-finish', 'bridge-result']);
  assert.deepEqual(JSON.parse(JSON.stringify(sent)), [{
    type: 'agentTextResult', context: 'root:/r', requestId: 'r1', window: 'w1', folders: ['/r'], ok: true,
  }]);
  assert.equal(errors.length, 0);
});

test('a refused delivery shows an error and replies with failure', async () => {
  const order = [];
  const { handler, sent, errors } = loadReview(async () => {
    order.push('deliver');
    return { ok: false, error: '目标已退出' };
  }, order);
  await handler(message);
  assert.deepEqual(order, ['deliver', 'toast-error', 'bridge-result']);
  assert.equal(errors.length, 1);
  assert.equal(sent.length, 1);
  assert.equal(sent[0].requestId, 'r1');
  assert.equal(sent[0].ok, false);
  assert.equal(sent[0].error, '目标已退出');
});

test('mid-flight host or workspace switch drops agentTextResult and passes origin guards to deliver', async () => {
  for (const next of [{ hostID: 'host-b' }, { wsId: 'ws-b' }]) {
    const order = [];
    const receivedOpts = [];
    let finish;
    const { handler, sent, errors, setFocus } = loadReview((opts) => {
      receivedOpts.push(opts);
      order.push('deliver-start');
      return new Promise((resolve) => {
        finish = () => { order.push('deliver-finish'); resolve({ ok: true }); };
      });
    }, order);
    const pending = handler(message, { hostID: 'host-a', wsId: 'ws-a' });
    await new Promise((resolve) => setImmediate(resolve));
    assert.equal(receivedOpts[0].hostID, 'host-a');
    assert.equal(receivedOpts[0].valid(), true);
    setFocus(next);
    assert.equal(receivedOpts[0].valid(), false);
    finish();
    await pending;
    assert.deepEqual(sent, [], `must not reply onto switched bridge (${JSON.stringify(next)})`);
    assert.deepEqual(errors, []);
  }
});
