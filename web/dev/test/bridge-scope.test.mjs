import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const source = fs.readFileSync(new URL('../../js/vsbridge.js', import.meta.url), 'utf8')
  .replace(/^import .*;\n/gm, '').replace(/^export /gm, '')
  + '\nmodule.exports = { connectBridge, expectWindow, expectWindowPending, clearExpectedWindow, sendToCode, trySendToCode, pendingFor, expectedWindowID, onBridge };';
const noWindow = '该上下文的 VS Code 还没打开';
const A = { type: 'open', context: 'root:/a', path: '/a/first.go', line: 3 };
const B = { type: 'open', context: 'root:/b', path: '/b/second.go', line: 9, column: 2, terminal: 'terminal-b' };
const ident = (ctx, suffix = 'a') => ({ context: ctx, suffix, token: `token-${suffix}`, scope: `/private/scope-${suffix}.code-workspace`, folders: [ctx.slice(5)] });
const wire = (msg, id) => ({ ...msg, window: `window-${id}`, folders: [msg.context.slice(5)] });

const hostClient = { host: 'self' };

function bridge(handlers = {}) {
  const sent = [], needed = [], notices = [], sockets = [], posts = [];
  let postFails = '';
  let feed = null, now = 1000;
  // One subscription of the window's event socket (events.js): the "bridge"
  // feed. Subscribing again replaces it, like the page's own subscribeFeed.
  class FakeSocket {
    open = true;
    constructor(ws, h) { this.ws = ws; this.options = { client: h.client, onText: (m) => h.onData(m), onState: (state) => h.onState?.(state), onStale: (d) => h.onStale?.(d), onRejected: (d, why) => h.onRejected?.(d, why) }; sockets.push(this); }
    sendJSON(msg) { sent.push(msg); return true; }
    close() { this.open = false; }
  }
  const events = {
    subscribeFeed: (src, ws, params, h) => { feed?.close(); feed = new FakeSocket(ws, h); return feed; },
    unsubscribeFeed: () => { feed?.close(); feed = null; },
    sendFeed: (src, msg) => !!feed?.open && feed.sendJSON(msg),
    feedIsOpen: () => !!feed?.open,
  };
  const api = { codeImage: async (body) => { posts.push(body); if (postFails) throw new Error(postFails); return { ok: true }; } };
  const sandbox = { module: { exports: {} }, ...events, api, activeClient: () => hostClient,
    toast: (message) => notices.push(message), Date: { now: () => now }, setTimeout: () => {} };
  vm.runInNewContext(source, sandbox, { filename: 'web/js/vsbridge.js' });
  const exported = sandbox.module.exports;
  exported.connectBridge('workspace', { needWindow: (ctx) => needed.push(ctx), ...handlers });
  const receive = (msg) => feed.options.onText(msg);
  const expect = (ctx, suffix) => {
    const i = ident(ctx, suffix);
    exported.expectWindow(ctx, i.token, i.scope, i.folders);
    return i;
  };
  const windows = (...ids) => receive({ type: 'windows', windows: ids.map((i) => ({
    context: i.context, window: `window-${i.suffix}`, workspaceFile: i.scope, folders: i.folders,
  })) });
  return { ...exported, sent, needed, notices, sockets, posts, failPosts: (why) => { postFails = why; }, receive, windows, expect, feed: () => feed, advance: (ms) => { now += ms; } };
}
const idFor = (msg) => (msg.context === A.context ? 'a' : 'b');
const failure = (msg, error = noWindow, id = idFor(msg)) => ({ ...wire(msg, id), type: 'error', error });
const ia = ident(A.context, 'a'), ib = ident(B.context, 'b');
const plain = (v) => JSON.parse(JSON.stringify(v));
const both = (b) => { b.expect(A.context, 'a'); b.expect(B.context, 'b'); b.windows(ia, ib); };

test('a first pending open binds only to its own actual frame once the URL resolves', () => {
  const b = bridge();
  assert.equal(b.sockets[0].options.client, hostClient, 'the bridge socket goes through the focused host client');
  b.expectWindowPending(A.context, 'token-a', [A.context.slice(5)]);
  b.sendToCode(A);
  assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), []);
  assert.equal(b.pendingFor(A.context), 1);
  assert.deepEqual(b.needed, [A.context]);
  b.expectWindow(A.context, 'token-a', ia.scope, [A.context.slice(5)]);
  b.windows({ ...ia, window: 'window-a' });
  assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [wire(A, 'a')]);
  assert.equal(b.pendingFor(A.context), 0);
});

test('a pending legacy root keeps its context while adopting server-issued native folders', () => {
  const b = bridge(), message = { ...A, context: 'root:/a/./' };
  b.expectWindowPending(message.context, 'token-a', ['/a/./']);
  b.sendToCode(message);
  b.windows({ ...ia, context: message.context, scope: '/private/old.code-workspace' });
  assert.equal(b.sent.length, 0, 'an unrelated native scope cannot answer the pending iframe');
  b.expectWindow(message.context, 'token-a', ia.scope, ['/a']);
  b.windows({ ...ia, context: message.context, folders: ['/a'] });
  assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [{ ...message, window: 'window-a', folders: ['/a'] }]);
  assert.equal(b.pendingFor(message.context), 0);
});

test('a pending request is cancelled rather than relabelled onto a newer frame', () => {
  const b = bridge();
  b.expectWindowPending(A.context, 'token-a', [A.context.slice(5)]);
  b.sendToCode(A);
  const newer = { ...ib, window: 'window-c', context: A.context };
  b.expectWindow(A.context, 'token-c', newer.scope, [A.context.slice(5)]);
  b.windows(newer);
  assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [], 'the queued A open must not move to the newer frame');
  assert.equal(b.pendingFor(A.context), 0);
});

test('queued editor opens follow their actual iframe lifetime', async (t) => {
  await t.test('a slow first URL and native connection open the file exactly once', () => {
    const b = bridge(), completed = [];
    b.expectWindowPending(A.context, ia.token, ia.folders);
    b.sendToCode(A, ok => completed.push(ok));
    b.advance(65000);
    b.windows(ia);
    assert.equal(b.sent.length, 0, 'the pending URL must still supply its actual scope');
    b.expectWindow(A.context, ia.token, ia.scope, ia.folders);
    b.windows(ia);
    assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [wire(A, 'a')]);
    assert.deepEqual(completed, [true]);
    assert.equal(b.pendingFor(A.context), 0);
    assert.deepEqual(b.notices, []);
  });

  await t.test('a scoped frame may wait for its native connection beyond thirty seconds', () => {
    const b = bridge(), completed = [];
    b.expect(A.context, 'a');
    b.sendToCode(A, ok => completed.push(ok));
    b.advance(45000);
    b.windows(ia);
    assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [wire(A, 'a')]);
    assert.deepEqual(completed, [true]);
  });

  await t.test('an offline frame failure or removal completes its pending request immediately', () => {
    const b = bridge(), completed = [];
    b.expectWindowPending(A.context, ia.token, ia.folders);
    b.sendToCode(A, ok => completed.push(ok));
    b.sockets[0].open = false;
    b.clearExpectedWindow(A.context, ia.token);
    assert.deepEqual(completed, [false]);
    assert.equal(b.pendingFor(A.context), 0);
    b.sockets[0].open = true;
    b.expectWindow(A.context, ia.token, ia.scope, ia.folders);
    b.windows(ia);
    assert.deepEqual(b.sent, []);
  });

  for (const [name, change] of [
    ['token', { token: 'replacement-token' }],
    ['scope', { scope: '/private/replacement.code-workspace' }],
    ['folders', { folders: ['/another-root'] }],
  ]) await t.test(`an offline ${name} change cancels rather than retargets the request`, () => {
    const b = bridge(), completed = [], next = { ...ia, ...change };
    b.expect(A.context, 'a');
    b.sendToCode(A, ok => completed.push(ok));
    b.sockets[0].open = false;
    b.expectWindow(A.context, next.token, next.scope, next.folders);
    assert.deepEqual(completed, [false]);
    assert.equal(b.pendingFor(A.context), 0);
    b.sockets[0].open = true;
    b.windows(next);
    assert.deepEqual(b.sent, []);
  });

  for (const nextWorkspace of ['another-workspace', null]) await t.test(`leaving for ${nextWorkspace || 'no workspace'} completes the old callback`, () => {
    const b = bridge(), completed = [];
    b.expectWindowPending(A.context, ia.token, ia.folders);
    b.sendToCode(A, ok => completed.push(ok));
    b.sockets[0].open = false;
    b.connectBridge(nextWorkspace, {});
    assert.deepEqual(completed, [false]);
    assert.equal(b.pendingFor(A.context), 0);
    assert.deepEqual(b.sent, []);
  });

  await t.test('late removal of an older token keeps the current frame request', () => {
    const b = bridge(), completed = [];
    b.expectWindowPending(A.context, ia.token, ia.folders);
    b.sendToCode(A, ok => completed.push(ok));
    b.clearExpectedWindow(A.context, 'old-token');
    b.expectWindow(A.context, ia.token, ia.scope, ia.folders);
    b.windows(ia);
    assert.deepEqual(completed, [true]);
    assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [wire(A, 'a')]);
  });

  await t.test('a request without an actual iframe cannot attach itself to a future one', () => {
    const b = bridge(), completed = [];
    assert.equal(b.sendToCode(A, ok => completed.push(ok)), false);
    assert.deepEqual(completed, [false]);
    assert.equal(b.pendingFor(A.context), 0);
    b.expect(A.context, 'a'); b.windows(ia);
    assert.deepEqual(b.sent, []);
  });

  await t.test('a queued retry is retired when its exact native connection is replaced', () => {
    const b = bridge();
    b.expect(A.context, 'a'); b.windows(ia); b.sendToCode(A);
    b.receive(failure(A));
    assert.equal(b.pendingFor(A.context), 1);
    b.windows({ ...ia, suffix: 'replacement' });
    assert.equal(b.pendingFor(A.context), 0);
    assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [wire(A, 'a')]);
  });
});

test('a native command runs only in the page owning the source connection', () => {
  const commands = [];
  const source = bridge({ onCommand: (m) => commands.push(['source', m.id]) });
  source.expect(A.context, 'a'); source.windows(ia);
  const other = bridge({ onCommand: (m) => commands.push(['other', m.id]) });
  other.expect(B.context, 'b'); other.windows(ib);
  const command = wire({ type: 'command', id: 'newTerminal', context: A.context }, 'a');
  source.receive(command);
  other.receive(command); // same broadcast in another same-workspace page
  assert.deepEqual(commands, [['source', 'newTerminal']], 'exactly one page executes the native command');
  source.receive({ ...command, window: 'window-old' });
  assert.deepEqual(commands, [['source', 'newTerminal']], 'a delayed command from an old frame is dropped');
});

test('Ask Agent/Let Agent Change results only reach the UI from the expected connection', () => {
  const b = bridge(); b.expect(A.context, 'a'); b.windows(ia);
  const got = [];
  b.onBridge('pickAgent', (m) => got.push(['pick', m.window, m.requestId]));
  b.onBridge('agentText', (m) => got.push(['text', m.window, m.requestId]));
  const base = { context: A.context, folders: [A.context.slice(5)] };
  // A delayed answer from an older actual frame is dropped, never rendered.
  b.receive({ ...base, type: 'pickAgent', window: 'window-old', requestId: 'r0' });
  b.receive({ ...base, type: 'agentText', window: 'window-old', requestId: 'r0', text: 'old', target: {} });
  assert.deepEqual(got, []);
  b.receive({ ...base, type: 'pickAgent', window: 'window-a', requestId: 'r1' });
  b.receive({ ...base, type: 'agentText', window: 'window-a', requestId: 'r1', text: 'File: a.go', target: { kind: 'terminal', terminal: 't7' } });
  assert.deepEqual(got, [['pick', 'window-a', 'r1'], ['text', 'window-a', 'r1']]);
});

test('retired workspace bridge callbacks cannot deliver editor context or clear the next workspace', () => {
  const b = bridge(), contexts = [], sends = [], resets = [];
  b.connectBridge('next-workspace', { onContext: (m) => contexts.push(m), onSend: (m) => sends.push(m), onDisconnect: () => resets.push(true) });
  const stale = b.sockets[0].options, live = b.sockets[1].options;
  stale.onText({ type: 'code_context', context: A.context, window: 'window-a', folders: [A.context.slice(5)], path: A.path });
  stale.onText({ type: 'send', context: A.context, window: 'window-a', folders: [A.context.slice(5)], path: A.path });
  stale.onState('retry');
  assert.deepEqual(contexts, []); assert.deepEqual(sends, []); assert.deepEqual(resets, []);
  const i = b.expect(B.context, 'b');
  b.windows(i);
  live.onText({ type: 'code_context', context: B.context, window: 'window-b', folders: [B.context.slice(5)], path: B.path });
  assert.equal(contexts.length, 1); assert.equal(contexts[0].path, B.path);
  live.onState('retry'); assert.equal(resets.length, 1);
});

test('VS Code error retries stay with their context and path', async (t) => {
  for (const [name, second] of [['different contexts', B], ['same context, different paths', { ...B, context: A.context }]]) {
    await t.test(name, () => {
      const b = bridge(); both(b);
      b.sendToCode(A); b.sendToCode(second);
      const secondID = second.context === A.context ? 'a' : 'b';
      assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [wire(A, 'a'), wire(second, secondID)]);
      b.receive(failure(A));
      assert.deepEqual(b.needed, [], 'an old error must not open the latest context');
      assert.equal(b.pendingFor(second.context), 0);
      assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [wire(A, 'a'), wire(second, secondID)], 'an old error must not resend the latest path');
      assert.deepEqual(b.notices, ['VS Code：' + noWindow]);
      b.receive(failure(second));
      assert.deepEqual(b.needed, [second.context], 'the latest request must still be tracked');
      assert.equal(b.pendingFor(second.context), 1);
      b.windows(...(second.context === A.context ? [ia] : [ia, ib]));
      assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [wire(A, 'a'), wire(second, secondID), wire(second, secondID)], 'retry the matching request with all its original fields');
    });
  }

  await t.test('same context and path from an older scope+connection never consumes the newer request', () => {
    const b = bridge();
    b.expect(A.context, 'a'); b.windows(ia); b.sendToCode(A);
    const c = ident(A.context, 'c'); b.expect(A.context, 'c'); b.windows(c); b.sendToCode(A);
    assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [wire(A, 'a'), wire(A, 'c')]);
    b.receive(failure(A)); // delayed answer from window-a for the identical context/path
    assert.deepEqual(b.needed, [], 'an old frame error must not reopen the visible frame');
    assert.equal(b.pendingFor(A.context), 0);
    assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [wire(A, 'a'), wire(A, 'c')], 'an old frame error must not resend the newer request');
    assert.deepEqual(b.notices, ['VS Code：' + noWindow]);
    b.receive(failure(A, noWindow, 'c'));
    assert.deepEqual(b.needed, [A.context]); assert.equal(b.pendingFor(A.context), 1);
    b.windows(c);
    assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [wire(A, 'a'), wire(A, 'c'), wire(A, 'c')], 'only its own connection may retry');
    const needed = b.needed.length;
    b.clearExpectedWindow(A.context, c.token); b.windows(c);
    b.receive(failure(A, noWindow, 'c'));
    assert.equal(b.needed.length, needed, 'a closed frame is not reopened by an in-flight error');
    assert.equal(b.pendingFor(A.context), 0);
  });

  await t.test('missing or unmatched error fields leave the latest request tracked', () => {
    for (const fields of [{}, { context: B.context }, { path: B.path }, { context: null, path: B.path },
      { context: A.context, path: B.path }, { context: B.context, path: A.path }]) {
      const b = bridge(); b.expect(B.context, 'b'); b.windows(ib); b.sendToCode(B);
      b.receive({ type: 'error', error: noWindow, ...fields });
      assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [wire(B, 'b')]); assert.deepEqual(b.needed, []);
      assert.equal(b.pendingFor(B.context), 0);
      assert.deepEqual(b.notices, ['VS Code：' + noWindow]);
      b.receive(failure(B));
      assert.equal(b.pendingFor(B.context), 1, 'unmatched errors must not clear B tracking');
    }
  });

  await t.test('matching business errors are visible and never retried', () => {
    const b = bridge(); b.expect(B.context, 'b'); b.windows(ib); b.sendToCode(B);
    b.receive(failure(B, '路径不在工作区根目录内'));
    assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [wire(B, 'b')]); assert.deepEqual(b.needed, []);
    assert.equal(b.pendingFor(B.context), 0);
    assert.deepEqual(b.notices, ['VS Code：路径不在工作区根目录内']);
    b.receive(failure(B));
    assert.deepEqual(b.needed, [], 'a consumed business error must not leave a retry candidate');
  });

  await t.test('an older business error does not consume the latest retry candidate', () => {
    const b = bridge(); both(b); b.sendToCode(A); b.sendToCode(B);
    b.receive(failure(A, '路径不在工作区根目录内'));
    assert.deepEqual(b.notices, ['VS Code：路径不在工作区根目录内']);
    assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [wire(A, 'a'), wire(B, 'b')]); assert.deepEqual(b.needed, []);
    b.receive(failure(B));
    assert.deepEqual(b.needed, [B.context]); assert.equal(b.pendingFor(B.context), 1);
  });

  await t.test('a delayed matching error is associated by fields rather than elapsed time', () => {
    const b = bridge(); b.expect(B.context, 'b'); b.windows(ib); b.sendToCode(B); b.advance(10000);
    b.receive(failure(B));
    assert.deepEqual(b.needed, [B.context]); assert.equal(b.pendingFor(B.context), 1);
    b.windows(ib); assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [wire(B, 'b'), wire(B, 'b')]);
  });

  await t.test('errors without a tracked request are displayed', () => {
    const b = bridge(); b.receive(failure(B));
    assert.deepEqual(b.notices, ['VS Code：' + noWindow]);
    assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), []); assert.deepEqual(b.needed, []);
  });

  await t.test('a matching error consumes its retry candidate only once', () => {
    const b = bridge(); b.expect(B.context, 'b'); b.windows(ib); b.sendToCode(B);
    b.receive(failure(B)); b.receive(failure(B));
    assert.deepEqual(b.needed, [B.context]); assert.equal(b.pendingFor(B.context), 1);
    assert.deepEqual(b.notices, ['VS Code：' + noWindow]);
    b.windows(ib); assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [wire(B, 'b'), wire(B, 'b')]);
  });
});

// E-01: a reopened tab reuses its scope. openvscode keeps an earlier
// connection of that scope alive after a drop (reconnection grace time), so
// the frame adopts only a connection registered after its URL reply (since),
// and of those the first one.
test('a reopened scope adopts only a connection newer than its URL reply', () => {
  const b = bridge();
  const scope = '/private/stable.code-workspace', folders = ['/a'];
  const win = (id, seq) => ({ context: A.context, window: id, seq, workspaceFile: scope, folders });
  b.expectWindow(A.context, 'token-new', scope, folders, 100);
  b.receive({ type: 'windows', windows: [win('window-old', 90)] });
  assert.equal(b.expectedWindowID(A.context), null, 'the lingering older connection does not answer for the new iframe');
  b.sendToCode(A);
  assert.equal(b.sent.length, 0);
  b.receive({ type: 'windows', windows: [win('window-old', 90), win('window-new', 105), win('window-later', 110)] });
  assert.equal(b.expectedWindowID(A.context), 'window-new');
  assert.deepEqual(JSON.parse(JSON.stringify(b.sent)), [{ ...A, window: 'window-new', folders }]);
});

// E-01 after a loomd restart every connection is new (new seq above since),
// including an orphan of the same scope that reconnects first: the frame
// stays with the extension host it adopted.
test('an adopted frame keeps its own extension host across an argo restart', () => {
  const b = bridge();
  const scope = '/private/stable.code-workspace', folders = ['/a'];
  const win = (id, seq, host) => ({ context: A.context, window: id, seq, host, workspaceFile: scope, folders });
  b.expectWindow(A.context, 'token-new', scope, folders, 100);
  b.receive({ type: 'windows', windows: [win('window-orphan', 90, 'h-orphan'), win('window-own', 105, 'h-own')] });
  assert.equal(b.expectedWindowID(A.context), 'window-own');
  b.receive({ type: 'windows', windows: [] }); // loomd restarts
  b.receive({ type: 'windows', windows: [win('window-orphan2', 200, 'h-orphan'), win('window-own2', 201, 'h-own')] });
  assert.equal(b.expectedWindowID(A.context), 'window-own2', 'the orphan reconnected first but is not this frame');
});

// BG139-01: loomd refused an operation because the bridge subscription had
// ended (its end frame was still on the way). It is never dropped silently:
// it waits for the subscription's next window list and goes out again to the
// same connection; when that connection is gone, or loomd rejects the message
// itself, the user is told. A passive follow is superseded by the next one.
test('an operation argo refused as stale is sent again after the bridge is back; otherwise the user is told', () => {
  const b = bridge();
  both(b);
  b.sendToCode(A);
  assert.equal(b.sent.length, 1);
  b.feed().options.onStale(b.sent[0]);
  assert.equal(b.sent.length, 1, 'not resent into the subscription that is ending');
  b.feed().options.onState('retry');
  b.windows(ia, ib); // the resubscribed bridge's snapshot
  assert.deepEqual(plain(b.sent), [wire(A, 'a'), wire(A, 'a')]);
  assert.deepEqual(b.notices, []);
  // Its connection is offline when the bridge comes back: it waits like any
  // queued operation, and is reported when that iframe goes away.
  b.sendToCode(B);
  b.feed().options.onStale(b.sent.at(-1));
  b.windows(ia);
  assert.equal(b.sent.length, 3);
  assert.equal(b.pendingFor(B.context), 1);
  assert.deepEqual(b.notices, []);
  b.clearExpectedWindow(B.context, 'token-b');
  assert.equal(b.notices.length, 1, 'a lost operation is reported');
  // loomd rejected the message itself.
  b.sendToCode(A);
  b.feed().options.onRejected(b.sent.at(-1), '消息太大');
  assert.match(b.notices.at(-1), /消息太大/);
  // A passive follow is superseded, not reported or resent.
  b.trySendToCode(A);
  const n = b.sent.length, notes = b.notices.length;
  b.feed().options.onStale(b.sent.at(-1));
  b.windows(ia, ib);
  assert.equal(b.sent.length, n);
  assert.equal(b.notices.length, notes);
});

// BG139-02: an Agent screenshot goes to VS Code over its own HTTP request with
// the same exact connection identity, never as a window-socket frame.
test('an image for VS Code is posted with its exact connection, not sent on the window socket', async () => {
  const b = bridge();
  both(b);
  const image = 'data:image/png;base64,AAAA';
  const results = [];
  b.sendToCode({ type: 'image', context: A.context, image }, (ok) => results.push(ok));
  await new Promise((r) => setTimeout(r, 0));
  assert.deepEqual(plain(b.sent), []);
  assert.deepEqual(plain(b.posts), [{ ws: 'workspace', type: 'image', context: A.context, image, window: 'window-a', folders: ['/a'] }]);
  assert.deepEqual(results, [true]);
  b.failPosts('打不开');
  b.sendToCode({ type: 'image', context: A.context, image }, (ok) => results.push(ok));
  await new Promise((r) => setTimeout(r, 0));
  assert.deepEqual(results, [true, false]);
  assert.match(b.notices.at(-1), /打不开/);
});
