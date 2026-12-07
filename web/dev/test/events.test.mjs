// web/js/events.js: the window's one event socket. The real module runs in a vm
// with a fake LiveSocket (events-harness.mjs): what is sent, what is dropped,
// and what a workspace switch and a lost connection do to the five feeds.
import test from 'node:test';
import assert from 'node:assert/strict';
import { pageEvents } from './events-harness.mjs';

const FEEDS = ['ui', 'bridge', 'watch', 'browser', 'background'];
function page() {
  const p = pageEvents();
  const log = {};   // src -> { data: [], states: [] }
  const handlers = (src) => (log[src] = { data: [], states: [] }, { onData: (m) => log[src].data.push(m), onState: (s, info) => log[src].states.push([s, info]) });
  const subscribeAll = (ws) => FEEDS.map((src) => p.subscribeFeed(src, ws, src === 'watch' ? { roots: ['/r'] } : {}, handlers(src)));
  return { ...p, log, handlers, subscribeAll };
}
const plain = (v) => JSON.parse(JSON.stringify(v));

test('five feeds share one socket, and a workspace switch opens no new one', () => {
  const p = page();
  p.subscribeAll('w1');
  assert.equal(p.sockets.length, 1);
  assert.equal(p.sock().path, '/api/events');
  p.sock().up();
  assert.deepEqual(plain(p.subscribes().map((m) => [m.src, m.ws])), FEEDS.map((s) => [s, 'w1']));
  for (const ws of ['w2', 'w1', 'w3']) { p.subscribeAll(ws); p.sock().sent.length = 0; }
  assert.equal(p.sockets.length, 1, 'switching never constructs another socket');
  assert.equal(p.sockets[0].closed, false);
});

test('subscribing before the socket is open waits for it, then sends every feed once', () => {
  const p = page();
  p.subscribeAll('w1');
  assert.deepEqual(p.sock().sent, []);
  assert.equal(p.log.ui.states.at(-1)[0], 'connecting');
  p.sock().up();
  assert.equal(p.subscribes().length, 5);
  assert.equal(p.log.ui.states.at(-1)[0], 'open');
});

test('subscribing again for a feed replaces it: same socket, new subscribe frame, old workspace dropped', () => {
  const p = page();
  p.subscribeAll('w1'); p.sock().up(); p.sock().sent.length = 0;
  p.subscribeFeed('ui', 'w2', {}, p.handlers('ui'));
  assert.deepEqual(plain(p.sock().sent), [{ type: 'subscribe', src: 'ui', ws: 'w2', sub: 6 }], 'a replace is one subscribe frame, no unsubscribe');
  p.frame('ui', 'w1', { type: 'late' });
  assert.deepEqual(p.log.ui.data, [], 'a frame for the workspace the feed left is dropped');
  p.frame('ui', 'w2', { type: 'hello' });
  assert.deepEqual(plain(p.log.ui.data), [{ type: 'hello' }]);
});

// The same feed and workspace subscribed again (another CLI, a retry): frames
// the old subscription wrote before loomd read the new subscribe arrive after
// it and name the same src and ws. Only sub tells them apart.
test('a frame or error of a replaced subscription is dropped, even for the same workspace', () => {
  const p = page();
  p.subscribeFeed('background', 'w1', { profile: 'A' }, p.handlers('background'));
  p.sock().up();
  const old = p.subOf('background', 'w1');
  p.subscribeFeed('background', 'w1', { profile: 'B' }, p.handlers('background'));
  const next = p.subOf('background', 'w1');
  assert.ok(old > 0 && next > old, `every subscribe sends a new sub (${old} → ${next})`);
  p.frame('background', 'w1', { profile: 'A' }, old);
  p.fail('background', 'w1', 'overflow', '跟不上', old);
  assert.deepEqual(p.log.background.data, []);
  assert.equal(p.log.background.states.at(-1)[0], 'open', 'the old end frame neither ends nor retries the new one');
  p.advance(10_000);
  assert.equal(p.subscribes().length, 2);
  p.frame('background', 'w1', { profile: 'B' });
  assert.deepEqual(plain(p.log.background.data), [{ profile: 'B' }]);
});

test('frames are routed by src and ws; unknown or malformed frames are ignored', () => {
  const p = page();
  p.subscribeAll('w1'); p.sock().up();
  p.frame('bridge', 'w1', { type: 'windows', windows: [] });
  p.frame('browser', 'w1', { type: 'tabs' });
  p.frame('browser', 'other', { type: 'tabs' });
  p.frame('nope', 'w1', { type: 'x' });
  p.sock().receive({ ws: 'w1', data: { type: 'no-src' } });
  p.sock().receive(null);
  p.sock().receive({ src: 'ui', ws: 'w1' }); // no data
  assert.equal(p.log.bridge.data.length, 1);
  assert.equal(p.log.browser.data.length, 1);
  assert.equal(p.log.ui.data.length, 0);
  assert.equal(p.log.watch.data.length, 0);
});

test('unsubscribe leaves one feed, drops its later frames, and keeps the socket', () => {
  const p = page();
  const feeds = p.subscribeAll('w1'); p.sock().up(); p.sock().sent.length = 0;
  p.unsubscribeFeed('watch');
  assert.deepEqual(plain(p.sock().sent), [{ type: 'unsubscribe', src: 'watch' }]);
  p.frame('watch', 'w1', { type: 'git' });
  assert.deepEqual(p.log.watch.data, []);
  assert.equal(p.sock().closed, false);
  // a feed's owner that was already replaced cannot end its successor
  const old = feeds[0];
  const next = p.subscribeFeed('ui', 'w2', {}, p.handlers('ui'));
  p.sock().sent.length = 0;
  p.unsubscribeFeed('ui', old);
  assert.deepEqual(p.sock().sent, []);
  p.frame('ui', 'w2', { type: 'hello' });
  assert.equal(p.log.ui.data.length, 1);
  p.unsubscribeFeed('ui', next);
  assert.equal(p.sock().sent.length, 1);
});

test('sendFeed tags the message with the feed workspace and refuses when it cannot send', () => {
  const p = page();
  assert.equal(p.sendFeed('ui', { type: 'present' }), false, 'no feed');
  p.subscribeFeed('ui', 'w1', {}, p.handlers('ui'));
  assert.equal(p.sendFeed('ui', { type: 'present' }), false, 'socket not open');
  assert.equal(p.feedIsOpen('ui'), false);
  p.sock().up();
  assert.equal(p.feedIsOpen('ui'), true);
  p.sock().sent.length = 0;
  assert.equal(p.sendFeed('ui', { type: 'present', present: true }), true);
  assert.deepEqual(plain(p.sock().sent), [{ src: 'ui', ws: 'w1', id: 1, data: { type: 'present', present: true } }]);
  p.subscribeFeed('ui', 'w2', {}, p.handlers('ui')); p.sock().sent.length = 0;
  p.sendFeed('ui', { type: 'present' });
  assert.equal(p.sock().sent[0].ws, 'w2', 'after a switch the message names the new workspace');
});

test('a lost socket tells every feed, and its reopening subscribes them all again with the latest workspace', () => {
  const p = page();
  let reconnects = 0;
  p.bus.on('transport-reconnect', () => reconnects++);
  p.subscribeAll('w1'); p.sock().up();
  p.subscribeFeed('ui', 'w2', {}, p.handlers('ui'));
  p.sock().down('retry', '已断开，1 秒后重连');
  for (const src of FEEDS) assert.equal(p.log[src].states.at(-1)[0], 'retry', `${src} hears the transport state`);
  assert.equal(p.feedIsOpen('ui'), false);
  p.sock().sent.length = 0;
  p.sock().up();
  const bySrc = Object.fromEntries(p.subscribes().map((m) => [m.src, m]));
  assert.equal(bySrc.ui.ws, 'w2');
  assert.deepEqual(plain(bySrc.watch), { type: 'subscribe', src: 'watch', ws: 'w1', sub: 9, roots: ['/r'] }, 'params are sent again, under a new sub');
  assert.equal(Object.keys(bySrc).length, 5);
  for (const src of FEEDS) assert.equal(p.log[src].states.at(-1)[0], 'open');
  assert.equal(reconnects, 1);
});

test('the transport state never overwrites a feed argo refused', () => {
  const p = page();
  p.subscribeAll('w1'); p.sock().up();
  p.fail('browser', 'w1', 'notfound', '工作区不存在');
  p.fail('watch', 'w1', 'unavailable', '文件监听不可用');
  p.sock().down('retry');
  assert.equal(p.log.browser.states.at(-1)[0], 'gone');
  assert.equal(p.log.watch.states.at(-1)[0], 'unavailable');
  assert.equal(p.log.ui.states.at(-1)[0], 'retry');
  assert.equal(p.log.watch.states.at(-1)[1].message, '文件监听不可用');
});

test('a refusal is final for that subscription and never retried; the feed may subscribe again', () => {
  const p = page();
  p.subscribeAll('w1'); p.sock().up(); p.sock().sent.length = 0;
  for (const code of ['invalid', 'notfound', 'forbidden', 'unsupported']) p.fail('bridge', 'w1', code, '不可订阅');
  assert.equal(p.log.bridge.states.at(-1)[0], 'gone');
  p.advance(60_000);
  assert.deepEqual(p.sock().sent, [], 'no automatic subscribe after a refusal');
  p.subscribeFeed('bridge', 'w2', {}, p.handlers('bridge'));
  assert.equal(p.subscribes().length, 1);
  p.frame('bridge', 'w2', { type: 'windows', windows: [] });
  assert.equal(p.log.bridge.states.at(-1)[0], 'open', 'the first message of the new subscription shows it works again');
});

test('a feed argo ended for a transient reason subscribes again on a bounded cycle (U049: 3 attempts)', () => {
  const p = page();
  p.subscribeAll('w1'); p.sock().up(); p.sock().sent.length = 0;
  p.fail('background', 'w1', 'overflow', '跟不上');
  assert.equal(p.log.background.states.at(-1)[0], 'retry');
  assert.equal(p.log.background.states.at(-1)[1].delay, 1000);
  p.advance(999);
  assert.deepEqual(p.sock().sent, []);
  p.advance(1);
  assert.deepEqual(plain(p.sock().sent), [{ type: 'subscribe', src: 'background', ws: 'w1', sub: 6 }]);
  p.fail('background', 'w1', 'overflow');
  assert.equal(p.log.background.states.at(-1)[1].delay, 2000);
  p.advance(2000);
  assert.equal(p.subscribes().length, 2);
  p.fail('background', 'w1', 'overflow', '跟不上');
  const last = p.log.background.states.at(-1);
  assert.equal(last[0], 'exhausted');
  assert.match(last[1].message, /3\/3/);
  p.advance(120_000);
  assert.equal(p.subscribes().length, 2, 'the third failure schedules no fourth attempt');
  // the other feeds were not touched
  for (const src of ['ui', 'bridge', 'watch', 'browser']) assert.equal(p.log[src].states.at(-1)[0], 'open');
});

test('a feed that stayed up for the stable period starts a new failure cycle', () => {
  const p = page();
  p.subscribeAll('w1'); p.sock().up();
  p.fail('background', 'w1', 'overflow'); p.advance(1000);
  p.fail('background', 'w1', 'overflow'); p.advance(2000);
  p.advance(5000);   // stable: back to a full budget
  p.fail('background', 'w1', 'overflow');
  assert.equal(p.log.background.states.at(-1)[1].attempt, 1, 'the cycle began again');
});

// BG139-01: loomd refuses one page message by its id (the subscription ended
// before the page saw the end frame, or the message is too large). That is
// about the message, never the subscription: the feed gets the message back
// (stale: to send again once it is subscribed; otherwise: to say why it failed).
test('a page message argo refused is handed back to its feed, and the feed state is unchanged', () => {
  const p = page();
  const back = [];
  p.subscribeFeed('bridge', 'w1', {}, { ...p.handlers('bridge'), onStale: (d) => back.push(['stale', d]), onRejected: (d, why) => back.push(['rejected', d, why]) });
  p.sock().up();
  p.sock().sent.length = 0;
  const open = { type: 'open', path: '/a' }, big = { type: 'open', path: '/b' };
  p.sendFeed('bridge', open); p.sendFeed('bridge', big);
  const [a, b] = p.sock().sent;
  const states = p.log.bridge.states.length;
  p.sock().receive({ src: 'bridge', ws: 'w1', type: 'error', code: 'stale', id: a.id, error: '订阅已变化' });
  p.sock().receive({ src: 'bridge', ws: 'w1', type: 'error', code: 'invalid', id: b.id, error: '消息太大' });
  p.sock().receive({ src: 'bridge', ws: 'w1', type: 'error', code: 'stale', id: a.id, error: 'again' }); // answered once
  p.sock().receive({ src: 'bridge', ws: 'w1', type: 'error', code: 'stale', id: 999, error: 'unknown' });
  assert.deepEqual(plain(back), [['stale', open], ['rejected', big, '消息太大']]);
  assert.equal(p.log.bridge.states.length, states, 'a refused message does not end or retry the feed');
  assert.equal(p.feedIsOpen('bridge'), true);
});

test('a stale error frame (an earlier workspace) is ignored', () => {
  const p = page();
  p.subscribeAll('w1'); p.sock().up();
  p.subscribeFeed('background', 'w2', {}, p.handlers('background'));
  const states = p.log.background.states.length;
  p.fail('background', 'w1', 'overflow');
  assert.equal(p.log.background.states.length, states);
  p.advance(10_000);
  assert.equal(p.subscribes().filter((m) => m.src === 'background' && m.ws === 'w1').length, 1, 'only the first subscribe named w1');
});

test('an exhausted transport is revived by choosing a workspace, like a new per-workspace socket was', () => {
  const p = page();
  p.subscribeAll('w1'); p.sock().up();
  p.sock().down('exhausted', '自动重连已停止（3/3）');
  assert.equal(p.log.ui.states.at(-1)[0], 'exhausted');
  assert.equal(p.sock().retries, 0);
  p.subscribeFeed('ui', 'w2', {}, p.handlers('ui'));
  assert.equal(p.sock().retries, 1, 'the switch asks the transport to try again');
  assert.equal(p.sockets.length, 1);
  p.sock().up();
  assert.equal(p.subscribes().filter((m) => m.src === 'ui').at(-1).ws, 'w2');
});

test('the user retry resubscribes feeds whose own cycle ran out', () => {
  const p = page();
  p.subscribeAll('w1'); p.sock().up();
  p.fail('background', 'w1', 'overflow'); p.advance(1000);
  p.fail('background', 'w1', 'overflow'); p.advance(2000);
  p.fail('background', 'w1', 'overflow');
  assert.equal(p.log.background.states.at(-1)[0], 'exhausted');
  const before = p.subscribes().length;
  p.bus.emit('manual-reconnect');
  assert.equal(p.subscribes().length, before + 1);
  assert.equal(p.subscribes().at(-1).src, 'background');
  assert.equal(p.log.background.states.at(-1)[0], 'open');
});

test('manual retry restores a spent feed budget after the transport starts reconnecting', () => {
  const p = page();
  p.subscribeAll('w1'); p.sock().up();
  p.fail('browser', 'w1', 'overflow'); p.advance(1000);
  p.fail('browser', 'w1', 'overflow'); p.advance(2000);
  p.fail('browser', 'w1', 'overflow');
  const feed = () => p.eventsInfo().feeds.find((f) => f.src === 'browser');
  assert.equal(feed().state, 'exhausted');
  assert.equal(feed().failures, 3);
  assert.equal(feed().exhausted, true);

  // retryAllSockets() runs before the manual-reconnect listeners. Its
  // synchronous connecting notification must not hide the spent feed cycle.
  p.sock().down('exhausted', '窗口连接自动重连已停止（3/3）');
  p.sock().retry();
  assert.equal(feed().state, 'connecting');
  assert.equal(feed().failures, 3);
  p.bus.emit('manual-reconnect');
  assert.equal(feed().state, 'connecting');
  assert.equal(feed().failures, 0);
  assert.equal(feed().exhausted, false);

  p.sock().up();
  p.frame('browser', 'w1', { type: 'tabs' });
  assert.equal(feed().state, 'open');
  const before = p.subscribes().length;
  p.fail('browser', 'w1', 'overflow', '恢复后的首次短暂错误');
  assert.equal(p.log.browser.states.at(-1)[0], 'retry');
  assert.equal(p.log.browser.states.at(-1)[1].attempt, 1);
  assert.equal(p.log.browser.states.at(-1)[1].delay, 1000);
  assert.equal(feed().failures, 1);
  assert.equal(feed().exhausted, false);
  p.advance(999);
  assert.equal(p.subscribes().length, before);
  p.advance(1);
  assert.equal(p.subscribes().length, before + 1, 'the first new overflow schedules an automatic retry');
  assert.equal(p.eventsInfo().feeds.find((f) => f.src === 'background').failures, 0, 'a healthy feed budget is untouched');
});

test('manual retry preserves final refusals, cancelled feeds and healthy budgets', () => {
  const p = page();
  p.subscribeAll('w1'); p.sock().up();
  p.fail('browser', 'w1', 'overflow'); p.advance(1000);
  p.fail('browser', 'w1', 'overflow'); p.advance(2000);
  p.fail('browser', 'w1', 'overflow');
  p.fail('browser', 'w1', 'forbidden', '授权已撤销');
  assert.equal(p.log.browser.states.at(-1)[0], 'gone');
  const before = p.subscribes().length;
  p.bus.emit('manual-reconnect');
  assert.equal(p.subscribes().length, before, 'a final refusal is not resubscribed');
  let feed = p.eventsInfo().feeds.find((f) => f.src === 'browser');
  assert.equal(feed.state, 'gone');
  assert.equal(feed.exhausted, true, 'a refusal does not rewrite the old cycle as a side effect');
  assert.equal(p.eventsInfo().feeds.find((f) => f.src === 'ui').failures, 0);

  p.unsubscribeFeed('browser');
  p.bus.emit('manual-reconnect');
  assert.equal(p.subscribes().length, before, 'a cancelled feed stays absent');
  assert.equal(p.eventsInfo().feeds.some((f) => f.src === 'browser'), false);
  for (const src of FEEDS) p.unsubscribeFeed(src);
  p.bus.emit('manual-reconnect');
  assert.equal(p.subscribes().length, before, 'disposal leaves no feed to revive');
  assert.equal(p.eventsInfo().feeds.length, 0);
});

test('host buses keep subscriptions and retirements on their own transport', () => {
  let focused = 'a';
  const host = (ref) => typeof ref === 'string' ? { hostID: ref } : ref;
  const p = pageEvents([], { globals: { activeClient: () => host(focused), activeHostID: () => focused, clientFor: host } });
  const got = [];
  const a = p.subscribeFeed('watch', 'same', {}, { onData: (m) => got.push(['a', m]) });
  const sa = p.sock(); sa.up();
  focused = 'b';
  p.subscribeFeed('watch', 'same', {}, { onData: (m) => got.push(['b', m]) });
  const sb = p.sock(); sb.up();
  sa.receive({ src: 'watch', ws: 'same', sub: sa.sent[0].sub, data: 'A' });
  sb.receive({ src: 'watch', ws: 'same', sub: sb.sent[0].sub, data: 'B' });
  assert.deepEqual(got, [['a', 'A'], ['b', 'B']]);
  p.unsubscribeFeed('watch', a);
  assert.equal(sa.sent.at(-1).type, 'unsubscribe');
  assert.equal(p.feedIsOpen('watch'), true, 'leaving A keeps B subscribed');
});

test('transport disconnect clears feed stableTimer and retryTimer', () => {
  const p = page();
  p.subscribeFeed('background', 'w1', {}, p.handlers('background'));
  p.subscribeFeed('browser', 'w1', {}, p.handlers('browser'));
  p.sock().up();

  // background fails once (1/3) and resubscribes after 1s -> stableTimer is now armed for 5s.
  p.fail('background', 'w1', 'overflow');
  p.advance(1000);
  assert.equal(p.eventsInfo().feeds.find((f) => f.src === 'background').failures, 1);

  // browser fails once -> retryTimer is armed for 1s.
  p.fail('browser', 'w1', 'overflow');
  assert.equal(p.eventsInfo().feeds.find((f) => f.src === 'browser').retrying, true);

  // Transport disconnects while background's stableTimer and browser's retryTimer are armed.
  p.sock().down('retry', '已断开');
  assert.equal(p.eventsInfo().feeds.find((f) => f.src === 'browser').retrying, false, 'disconnect clears feed retryTimer');

  // Advancing past STABLE_CONNECTION_MS while disconnected must NOT reset background's failure budget.
  p.advance(10_000);
  assert.equal(p.eventsInfo().feeds.find((f) => f.src === 'background').failures, 1, 'disconnect cleared feed stableTimer so disconnected time cannot reset cycle');
});

test('reentrant onOpen subscribe/unsubscribe neither subscribes removed feeds nor double-subscribes new feeds', () => {
  const p = page();
  const cStates = [];
  const bStates = [];
  p.subscribeFeed('a', 'w1', {}, {
    onState: (state) => {
      if (state === 'open') {
        p.unsubscribeFeed('b');
        p.subscribeFeed('c', 'w1', {}, { onState: (s) => cStates.push(s) });
      }
    },
  });
  p.subscribeFeed('b', 'w1', {}, { onState: (s) => bStates.push(s) });
  p.sock().sent.length = 0;

  p.sock().up();
  const subs = p.subscribes().map((m) => m.src);
  assert.deepEqual(subs, ['a', 'c'], 'removed feed b is skipped and newly added feed c is subscribed exactly once');
  assert.equal(bStates.includes('open'), false, 'unsubscribed feed b never receives open');
  assert.deepEqual(cStates, ['open'], 'newly subscribed feed c receives open once');
});

test('sendSubscribe checks sock.send return value before arming stableTimer or notifying open', () => {
  const p = page();
  p.subscribeFeed('background', 'w1', {}, p.handlers('background'));
  p.sock().up();
  // Spend 1 failure so we can detect whether stableTimer incorrectly resets cycle.
  p.fail('background', 'w1', 'overflow');
  p.advance(1000);
  assert.equal(p.eventsInfo().feeds.find((f) => f.src === 'background').failures, 1);
  p.sock().down('retry');

  // Next open has sock.send returning false (dropping socket): must not notify open or arm stableTimer.
  const origSend = p.sock().send.bind(p.sock());
  p.sock().send = () => false;
  const statesBefore = p.log.background.states.length;
  p.sock().up();
  assert.equal(p.log.background.states.length, statesBefore, 'failed sock.send does not notify open');
  p.advance(10_000);
  assert.equal(p.eventsInfo().feeds.find((f) => f.src === 'background').failures, 1, 'failed sock.send does not arm stableTimer');
  p.sock().send = origSend;
});
