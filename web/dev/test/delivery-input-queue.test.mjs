import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { orderedInput } from '../../js/inputbatch.js';
import * as model from '../../js/delivery-model.js';

const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
function select(source, start, end) {
  const a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a, `production section ${start}`);
  return source.slice(a, b).replaceAll('export ', '');
}
function deferred() {
  let resolve;
  const promise = new Promise(done => { resolve = done; });
  return { promise, resolve };
}

test('queue dialog keeps a delivery refusal visible with pending messages and clears it after recovery', () => {
  const me = {}, hold = { replaceChildren(...parts) { this.text = parts.filter(x => typeof x === 'string').join(''); } };
  const show = vm.runInNewContext(`${select(read('delivery.js'), '  function show(v) {', '\n  // FT23-02')}; show`, {
    me, dialog: me, hold, run: 'fixture-run', source: null, M: model, blocked: '', current: () => true, request: 0, revision: 0, app: { agents: new Map() },
    setQueued() {}, list: { replaceChildren() {} }, item: it => it, laterItem: it => it,
    h: () => ({}),
  });
  const notice = '终端服务版本旧，自动投递暂停；可手动在终端输入，终端服务下次重启后生效';
  for (const reason of ['', notice, 'Agent 正在工作，完成后按顺序送达']) {
    show({ state: 'done', items: [{ id: 'pending' }], hold: reason, notice });
    assert.equal(hold.text, reason && reason !== notice ? `${reason} · ${notice}` : notice,
      'the current hold precedes a distinct notice; identical reasons appear once');
  }
  const current = 'Agent 在等你回答，回答后它继续工作，完成后再送达';
  const historical = '旧版自动消息缺少原会话身份，结果不自动回传';
  show({ state: 'waiting', items: [{ id: 'pending' }], hold: current, notice: historical });
  assert.equal(hold.text, `${current} · ${historical}`, 'historical context must preserve the current waiting reason');
  show({ state: 'waiting', items: [{ id: 'pending' }], hold: current, notice: '' });
  assert.equal(hold.text, current, 'a current hold needs no supplementary notice');
  show({ state: 'done', items: [], hold: '', notice: historical });
  assert.equal(hold.text, historical, 'an empty queue retains its historical notice');
  show({ state: 'done', items: [], hold: '', notice: '' });
  assert.equal(hold.text, '', 'successful delivery clears the refusal');
  show({ state: 'done', items: [{ id: 'next' }], hold: '', notice: '' });
  assert.equal(hold.text, '马上送达', 'a ready queue still uses its normal hint');
});

// Use the production queue, delivery function and terminal write callbacks.
// Only the HTTP transport and the pane/host lookup are injected.
function fixture({ refusal = null } = {}) {
  const release = deferred(), entered = deferred(), queued = deferred();
  const pending = [], posts = [], notices = [];
  let host = 'host-a', alive = true;
  const queue = orderedInput(() => false, async () => {
    entered.resolve();
    await release.promise;
    return true;
  });
  const pane = {
    isAgentPane: true, info: { cwd: '/work', title: 'Manual agent' },
    inputQueue: () => ({ run: (fn, ms) => {
      const result = queue.run(fn, ms);
      queued.resolve();
      return result;
    } }),
  };
  const apiFor = hostID => ({
    terminalQuick: async (id, data, submit, opts) => {
      posts.push({ hostID, id, data, submit, opts });
      if (refusal) throw refusal;
      return { ok: true };
    },
    terminalWrite: async (id, data, opts) => {
      posts.push({ hostID, id, data, opts });
      return { ok: true };
    },
  });
  const paneOf = (id, hostID) => {
    assert.equal(id, 'manual');
    assert.equal(hostID, 'host-a');
    return pane;
  };
  const context = {
    apiFor, paneOf, activeHostID: () => host, REQUEST_TIMEOUT_MS: 3000,
    toast: (...args) => notices.push(args), toastError: (...args) => notices.push(args),
  };
  const writes = vm.runInNewContext(`${select(read('terminals.js'), 'export async function writeTo(', '// Put a non-terminal pane')}; ({writeTo, quickTo, quickSend})`, context);
  const deliver = vm.runInNewContext(`${select(read('delivery.js'), 'export async function deliver(', '// Where a target Agent')}; deliver`, {
    ...context, ...writes, M: model, app: { ui: { ctx: 'work' }, terms: new Map(), agents: new Map() },
    targetTerminal: () => null, focusTerminal: () => assert.fail('background chat must not focus'),
  });
  const keep = promise => { pending.push(promise); return promise; };
  return {
    posts, notices, writes, queued: queued.promise,
    async blockInput() {
      keep(queue.push(new TextEncoder().encode('earlier input')));
      await entered.promise;
    },
    send: () => keep(deliver({ terminal: 'manual', target: { engine: 'claude', session: 'native', run: null },
      text: 'queued chat', submit: true, hostID: 'host-a', valid: () => alive,
      notify: false, focus: false, attempt: 'one-attempt', waitLink: 321 })),
    keep, release: release.resolve,
    switchHost: () => { host = 'host-b'; }, dispose: () => { alive = false; },
    async close() {
      release.resolve();
      await Promise.allSettled(pending);
    },
  };
}

test('manual chat delivery checks lifetime after queued terminal input', async t => {
  for (const change of ['host switch', 'pane disposal', 'no change']) {
    await t.test(change, async () => {
      const f = fixture();
      try {
        await f.blockInput();
        const sent = f.send();
        await f.queued;
        assert.equal(f.posts.length, 0, 'chat waits behind the earlier HTTP input');
        if (change === 'host switch') f.switchHost();
        if (change === 'pane disposal') f.dispose();
        f.release();
        const result = await sent;
        if (change !== 'no change') {
          assert.equal(f.posts.length, 0, 'invalid queued chat must send zero HTTP requests and bytes');
          assert.equal(result.ok, false);
          assert.equal(result.cancelled, true, 'caller can distinguish cancellation from refusal');
          assert.equal(result.error, '已取消');
          assert.equal(f.notices.length, 0);
        } else {
          assert.equal(result.ok, true);
          assert.equal(result.delivered, true);
          assert.equal(f.posts.length, 1, 'valid chat is sent exactly once');
          const post = f.posts[0];
          assert.equal(post.hostID, 'host-a');
          assert.equal(post.data, model.directPayload('queued chat', { agent: true }));
          assert.equal(post.submit, true);
          assert.equal(post.opts.attempt, 'one-attempt');
          assert.equal(post.opts.waitLink, 321);
          assert.equal(post.opts.target.session, 'native');
          assert.equal('valid' in post.opts, false, 'local guard is not passed to the HTTP API');
        }
      } finally { await f.close(); }
    });
  }
});

test('ordinary terminal writes retain their explicitly selected host', async t => {
  for (const method of ['writeTo', 'quickTo', 'quickSend']) {
    await t.test(method, async () => {
      const f = fixture();
      try {
        await f.blockInput();
        const sent = f.keep(method === 'writeTo'
          ? f.writes.writeTo('manual', 'authorized', 'host-a')
          : f.writes[method]('manual', 'authorized', true, { hostID: 'host-a' }));
        await f.queued;
        f.switchHost();
        f.release();
        const result = await sent;
        assert.equal(method === 'quickSend' ? result.ok : result, true);
        assert.equal(f.posts.length, 1);
        assert.equal(f.posts[0].hostID, 'host-a');
        assert.equal(f.posts[0].data, 'authorized');
      } finally { await f.close(); }
    });
  }
});

test('queued quickSend preserves the server refusal result', async () => {
  const f = fixture({ refusal: Object.assign(new Error('dialog needs an answer'), { status: 409, body: { code: 'needs-answer' } }) });
  try {
    await f.blockInput();
    const sent = f.keep(f.writes.quickSend('manual', 'question', true, { hostID: 'host-a' }));
    await f.queued;
    f.release();
    const result = await sent;
    assert.equal(result.ok, false);
    assert.equal(result.code, 'needs-answer');
    assert.equal(result.message, 'dialog needs an answer');
    assert.equal(f.notices.length, 0);
  } finally { await f.close(); }
});

test('UX-03/06/21: deliver() supports floating panes, refuses unsupported modes on unmanaged/plain terminals, and prepends DISCUSS_PREFIX on readonly', async () => {
  const posts = [], writes = [], toasts = [];
  const panes = new Map([
    ['float-unmanaged', { floating: true, isAgentPane: true, info: { cwd: '/work', title: 'Float CLI' } }],
    ['plain-shell', { isAgentPane: false, bracketedMode: false, info: { cwd: '/work', title: 'Plain Shell' } }],
  ]);
  const deliver = vm.runInNewContext(`${select(read('delivery.js'), 'export async function deliver(', '// Where a target Agent')}; deliver`, {
    M: model,
    app: { ui: { ctx: 'work' }, terms: new Map([['plain-shell', { cwd: '/work' }]]), agents: new Map() },
    apiFor: () => ({}),
    activeHostID: () => 'host-a',
    paneOf: id => panes.get(id) || null,
    targetTerminal: () => null,
    focusTerminal() {},
    toast: (msg, kind) => toasts.push({ msg, kind }),
    toastError() {},
    errorLine: e => e.message,
    quickSend: async (id, data, submit, opts) => { posts.push({ id, data, submit, opts }); return { ok: true }; },
    writeTo: async (id, data) => { writes.push({ id, data }); return true; },
  });

  // Floating unmanaged pane with target: null succeeds (not in app.terms) and prepends DISCUSS_PREFIX on readonly.
  const okFloat = await deliver({ terminal: 'float-unmanaged', target: null, text: 'check this', submit: true, readonly: true, hostID: 'host-a', focus: false });
  assert.equal(okFloat.ok, true);
  assert.equal(posts.length, 1);
  assert.equal(posts[0].data, model.directPayload(model.DISCUSS_PREFIX + 'check this', { agent: true }));

  // Unmanaged CLI refuses notBefore, queue, interrupt, steer pre-write with 0 HTTP/PTY writes.
  for (const opts of [{ notBefore: Date.now() + 60000 }, { when: 'queue' }, { when: 'interrupt' }, { when: 'steer' }]) {
    const r = await deliver({ terminal: 'float-unmanaged', target: null, text: 'blocked', ...opts, hostID: 'host-a', notify: true });
    assert.equal(r.ok, false);
    assert.equal(r.notSent, true);
    assert.match(r.error, /手动启动的 CLI 不支持/);
  }
  assert.equal(posts.length, 1, 'refused modes make zero quickSend calls');

  // Plain shell refuses unsupported modes with plain-terminal wording; normal send still calls writeTo.
  const plainRefused = await deliver({ terminal: 'plain-shell', text: 'ls', when: 'queue', hostID: 'host-a', notify: false });
  assert.equal(plainRefused.ok, false);
  assert.equal(plainRefused.notSent, true);
  assert.match(plainRefused.error, /普通终端不支持/);
  assert.equal(writes.length, 0);

  const plainOk = await deliver({ terminal: 'plain-shell', text: 'ls', when: 'auto', submit: true, hostID: 'host-a', focus: false });
  assert.equal(plainOk.ok, true);
  assert.equal(writes.length, 1);
});

test('UX-21: composer renderLast hides lastQueue when queueRun is null and shows it for managed runs', () => {
  const node = () => ({ hidden: false, textContent: '', title: '', dataset: {}, setAttribute() {} });
  const elements = Object.fromEntries(['last', 'lastTime', 'status', 'lastText', 'lastRef', 'lastQueue', 'lastWithdraw', 'lastRetry', 'lastCancel'].map(k => [k, node()]));
  const state = { lastView: null, attempt: null };
  const renderLast = vm.runInNewContext(`${select(read('delivery.js'), '  function renderLast() {', '\n  function failed(')}; renderLast`, {
    M: model, state, ...elements, setTime() {},
  });
  state.lastView = { at: 1, kind: 'unknown', state: model.UNKNOWN_DELIVERY_MESSAGE, queueRun: null };
  renderLast();
  assert.equal(elements.lastQueue.hidden, true, 'unmanaged single-target hides 查看队列');
  state.lastView = { at: 1, kind: 'unknown', state: model.UNKNOWN_DELIVERY_MESSAGE, queueRun: 'run-managed' };
  renderLast();
  assert.equal(elements.lastQueue.hidden, false, 'managed single-target shows 查看队列');
  state.lastView = { at: 1, kind: 'queued', state: '已排队' };
  renderLast();
  assert.equal(elements.lastQueue.hidden, false, 'legacy undefined queueRun stays managed');
});
