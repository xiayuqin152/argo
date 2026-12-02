import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import * as M from '../../js/delivery-model.js';

// Reuse the production dialog/API/feed fixture; delay only its HTTP writes.
const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const source = fs.readFileSync(new URL('./delivery-queue-refresh.test.mjs', import.meta.url), 'utf8');
let fixture = source.slice(0, source.indexOf("test('successful native hide"))
  .replace(/^import .*;\n/gm, '').replace(/^const read = .*;\n/m, '');
const declaration = "let host = 'host-a', confirm = false, holdNextQueue = false, failedReads = 0, failHide = false;";
assert.ok(fixture.includes(declaration));
fixture = fixture.replace(declaration, declaration + '\n  let writeGate = null; const attempts = [];');
const clientReturn = '    return clients.get(hostID);\n  }\n  const sandbox';
assert.ok(fixture.includes(clientReturn));
fixture = fixture.replace(clientReturn, `
    const client = clients.get(hostID);
    if (!client.actionWrapped) {
      client.actionWrapped = true;
      const fetch = client.fetch;
      client.fetch = async (path, init) => {
        attempts.push({ method: init.method, path });
        const gate = writeGate; writeGate = null;
        if (gate && !gate.after) { gate.entered = true; await gate.promise; }
        const response = await fetch(path, init);
        if (gate && gate.after) { gate.entered = true; await gate.promise; }
        return response;
      };
    }
    return client;
  }
  const sandbox`);
const expose = '    app, panes, calls, held, notices, setQueue, queue, current, event,';
assert.ok(fixture.includes(expose));
fixture = fixture.replace(expose, expose + '\n    attempts, holdWrite(after = false) { writeGate = deferred(); writeGate.after = after; return writeGate; },');
const context = { read, fs, vm, assert, createDOM, M, performance, Blob, FormData, Date, console, URLSearchParams, setImmediate, structuredClone, AbortController, AbortSignal };
vm.runInNewContext(fixture + '\nglobalThis.fixture = { page, native, pending, view, settle };', context);
const { page, native, pending, view, settle } = context.fixture;
async function seed(items = [native('retired')]) {
  const p = page(); p.setQueue('host-a', 'run-a', view('run-a', items)); await p.boot(); await p.open(); p.confirm(true); return p;
}
const deletes = p => p.attempts.filter(x => x.method === 'DELETE' && /\/native(?:\?|$)/.test(x.path)).length;

test('two confirmed hides send one DELETE until the first success or failure settles', async t => {
  for (const after of [false, true]) for (const failure of [false, true]) await t.test(`${after ? 'reply' : 'request'}/${failure ? 'failure' : 'success'}`, async () => {
    const p = await seed(); if (failure) p.failHide();
    const hide = [...p.current().querySelectorAll('button')].find(x => x.textContent === '移除 Argo 记录');
    const gate = p.holdWrite(after), first = p.hide(); await settle(); assert.equal(gate.entered, true);
    try {
      // A successful server event may already remove the row before its HTTP
      // receipt. A click/confirmation queued on that old row must also stop.
      await hide._on.click(); await settle();
      assert.equal(deletes(p), 1, 'the second confirmation cannot start another write');
      assert.ok(p.notices.some(x => /正在更新.*未重复移除记录/.test(x)));
    } finally { gate.resolve(); await first; }
    assert.equal(deletes(p), 1);
    assert.equal(p.current().querySelectorAll('.dq-native').length, failure ? 1 : 0);
    assert.equal(p.notices.filter(x => /fixture hide refused/.test(x)).length, failure ? 1 : 0);
    if (failure) {
      await p.hide();
      assert.equal(deletes(p), 2, 'an explicit retry on the refreshed row is allowed after failure');
      assert.equal(p.current().querySelectorAll('.dq-native').length, 0);
    }
    p.close();
  });
});

test('GET can refresh a row during a write without reopening its hide action', async () => {
  const p = await seed(), gate = p.holdWrite(), first = p.hide(); await settle();
  try {
    const old = p.current().querySelector('.dq-native');
    p.setQueue('host-a', 'run-a', view('run-a', [{ ...native('retired'), text: 'fixture retired updated' }]));
    p.event('host-a', 'run-a'); await settle();
    assert.notEqual(p.current().querySelector('.dq-native'), old, 'GET has actually replaced the row while the write is pending');
    await p.hide(); assert.equal(deletes(p), 1, 'a new row during the pending write remains blocked');
  } finally { gate.resolve(); await first; }
  assert.equal(p.current().querySelectorAll('.dq-native').length, 0);
  assert.equal(p.app.agents.get('run-a').nativeHistory, 0); p.close();
});

test('a hide confirmation predating another act write is rejected even when the GET does not replace its row', async () => {
  const p = await seed([pending('ordinary'), native('retained')]);
  const confirm = p.holdConfirm(), hidden = p.hide(); await settle();
  const gate = p.holdWrite(), sent = p.clickSend(); await settle(); assert.equal(gate.entered, true);
  try {
    p.hold(); p.event('host-a', 'run-a'); await settle();
    confirm.resolve(true); await hidden;
    assert.equal(deletes(p), 0, 'any act write invalidates an older hide confirmation');
    assert.equal(p.attempts.length, 1);
  } finally { gate.resolve(); await sent; }
  p.held[0].resolve(); await settle();
  assert.equal(p.app.agents.get('run-a').nativeHistory, 1);
  assert.equal(p.current().querySelectorAll('.dq-send-now').length, 0); p.close();
});

test('two confirmations opened before the first act still produce one write', async () => {
  const p = await seed(), confirm = p.holdConfirm();
  const first = p.hide(), second = p.hide(); await settle();
  const gate = p.holdWrite(); confirm.resolve(true); await settle();
  try { assert.equal(deletes(p), 1); } finally { gate.resolve(); await Promise.all([first, second]); }
  assert.equal(deletes(p), 1); assert.equal(p.queue('host-a', 'run-a').items.length, 0); p.close();
});

test('a finished failed write still invalidates an older confirmation while its recovery GET is pending', async () => {
  const p = await seed(), firstConfirm = p.holdConfirm(), first = p.hide(); await settle();
  const oldConfirm = p.holdConfirm(), old = p.hide(); await settle();
  p.failHide(); p.hold(); firstConfirm.resolve(true); await first;
  assert.equal(p.held.length, 1, 'the failure has finished; its recovery GET is still pending');
  const row = p.current().querySelector('.dq-native');
  oldConfirm.resolve(true); await old;
  assert.equal(deletes(p), 1, 'the old confirmation remains invalid after the in-flight write count returns to zero');
  assert.equal(p.current().querySelector('.dq-native'), row, 'no row replacement was needed to invalidate this confirmation');
  assert.ok(p.notices.some(x => /已变化，未移除记录/.test(x)));
  p.held[0].resolve(); await settle();
  await p.hide(); assert.equal(deletes(p), 2, 'a new explicit retry on the recovered row is valid');
  assert.equal(p.current().querySelectorAll('.dq-native').length, 0); p.close();
});
