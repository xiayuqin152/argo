// web/js/agents-feed.js (OR-014): the Agent events of every workspace are one
// "agents" subscription of the window socket. The real events.js and
// agents-feed.js run in a vm with a fake transport (events-harness.mjs).
import test from 'node:test';
import assert from 'node:assert/strict';
import { pageEvents } from './events-harness.mjs';

function page(ids = ['w1', 'w2', 'w3']) {
  const p = pageEvents([{ file: 'agents-feed.js', names: ['agentEventsFeed'] }]);
  const log = { reads: [], events: [], renames: [], launches: [], wakes: [], terminalStates: [], opens: 0, reconnects: 0 };
  const ws = { ids };
  p.bus.on('transport-reconnect', () => log.reconnects++);
  const feed = () => p.agentEventsFeed({
    workspaces: () => ws.ids,
    read: (id) => log.reads.push(id),
    onEvent: (m) => log.events.push([m.ws, m.run]),
    onRename: (m) => log.renames.push([m.ws, m.terminal]),
    onLaunch: (m) => log.launches.push(m.ws),
    onWakes: (m) => log.wakes.push([m.ws, m.terminal]),
    onTerminalState: (m) => log.terminalStates.push([m.ws, m.terminal]),
    onOpen: () => log.opens++,
  });
  // loomd's frame of the window feed: no ws on the envelope, ws in the event
  const agentFrame = (data) => p.frame('agents', undefined, data);
  return { ...p, log, ws, feed, agentFrame };
}
const agentSubs = (p) => p.subscribes().filter((m) => m.src === 'agents');

test('one subscription without ws for every workspace; each workspace is read once when it opens', () => {
  const p = page();
  const f = p.feed();
  assert.equal(p.sockets.length, 1);
  assert.deepEqual(p.log.reads, [], 'nothing is read before the stream is open');
  p.sock().up();
  assert.deepEqual(agentSubs(p).map((m) => ({ ...m })), [{ type: 'subscribe', src: 'agents', ws: '', sub: 1 }]);
  assert.deepEqual(p.log.reads, ['w1', 'w2', 'w3']);
  assert.equal(p.log.opens, 1);
  f.sync();
  assert.deepEqual(p.log.reads, ['w1', 'w2', 'w3'], 'an unchanged list reads nothing again');
  p.ws.ids = ['w1', 'w3', 'w4'];
  f.sync();
  assert.deepEqual(p.log.reads, ['w1', 'w2', 'w3', 'w4'], 'a new workspace is read once');
  assert.equal(agentSubs(p).length, 1, 'a list change never subscribes again');
  assert.equal(p.sockets.length, 1);
});

test('events, renames and launch changes are dispatched by the ws they carry; unknown workspaces and other feeds are dropped', () => {
  const p = page();
  p.feed();
  p.sock().up();
  p.agentFrame({ run: 'r1', ws: 'w1', revision: 'a' });
  p.agentFrame({ run: 'r3', ws: 'w3', revision: 'b' });
  p.agentFrame({ run: 'r2', ws: 'w2', removed: true });
  p.agentFrame({ run: '', ws: 'w2', terminal: 't9', title: 'x' });
  p.agentFrame({ run: '', ws: 'w3', launch: true });
  p.agentFrame({ run: '', ws: 'gone', launch: true });
  p.agentFrame({ run: 'rx', ws: 'gone', revision: 'c' });
  p.agentFrame({ run: 'ry', revision: 'd' });
  p.frame('ui', 'w1', { run: 'ru', ws: 'w1' });
  assert.deepEqual(p.log.events, [['w1', 'r1'], ['w3', 'r3'], ['w2', 'r2']]);
  assert.deepEqual(p.log.renames, [['w2', 't9']]);
  assert.deepEqual(p.log.launches, ['w3'], 'FT72-02: a pending-launch change is not an Agent event');
});

test('a workspace removed from the list stops receiving events; adding it back reads it again', () => {
  const p = page();
  const f = p.feed();
  p.sock().up();
  p.ws.ids = ['w1', 'w3'];
  f.sync();
  p.agentFrame({ run: 'r2', ws: 'w2', revision: 'a' });
  assert.deepEqual(p.log.events, []);
  p.ws.ids = ['w1', 'w2', 'w3'];
  f.sync();
  assert.deepEqual(p.log.reads, ['w1', 'w2', 'w3', 'w2']);
});

test('one reconnect: one transport-reconnect, one subscribe, every workspace read once', () => {
  const p = page(['w1', 'w2', 'w3', 'w4', 'w5', 'w6', 'w7', 'w8']);
  p.feed();
  p.sock().up();
  p.log.reads.length = 0;
  p.sock().sent.length = 0;
  p.sock().down('retry', '已断开，1 秒后重连');
  p.sock().up();
  assert.equal(p.log.reconnects, 1, 'eight workspaces, still one re-read of the lists');
  assert.equal(agentSubs(p).length, 1);
  assert.deepEqual(p.log.reads, ['w1', 'w2', 'w3', 'w4', 'w5', 'w6', 'w7', 'w8']);
  assert.equal(p.log.opens, 2);
  assert.equal(p.sockets.length, 1);
});

test('the feed is core: its own failure stays visible until the user retry brings it back', () => {
  const p = page();
  const f = p.feed();
  p.sock().up();
  const [feed] = [...p.coreFeeds];
  assert.equal(feed?.src, 'agents', 'the Agent feed counts for the status bar');
  // three transient ends in a row (each before the 5 s stable period)
  for (const wait of [1000, 2000, 0]) {
    p.fail('agents', undefined, 'overflow', '页面没有及时读取');
    p.advance(wait);
  }
  assert.equal(feed.state, 'exhausted');
  assert.match(feed.message, /自动重连已停止（3\/3）/);
  assert.ok(p.coreFeeds.has(feed), 'still counted: the status bar shows 自动重连已停止');
  p.log.reads.length = 0;
  p.bus.emit('manual-reconnect');
  assert.equal(feed.state, 'open');
  assert.deepEqual(p.log.reads, ['w1', 'w2', 'w3'], 'the user retry reads every workspace again');
  assert.equal(p.log.reconnects, 0, 'a feed resubscription is not a transport reconnect');
  f.sync();
});

test('close unsubscribes a background feed and drops later events', () => {
  const p = page();
  const f = p.feed();
  p.sock().up();
  f.close();
  assert.equal(p.feedIsOpen('agents'), false);
  assert.equal(p.sock().sent.at(-1).type, 'unsubscribe');
  p.agentFrame({ run: 'late', ws: 'w1' });
  assert.deepEqual(p.log.events, []);
});

test('a new window socket (back from the back/forward cache) reads every workspace again', () => {
  const p = page();
  p.feed();
  p.sock().up();
  p.log.reads.length = 0;
  // pagehide closed the socket without telling the feeds; pageshow builds a new one
  p.sock().closed = true;
  p.subscribeFeed('ui', 'w1', {}, {});
  assert.equal(p.sockets.length, 2);
  p.sock().up();
  assert.deepEqual(p.log.reads, ['w1', 'w2', 'w3']);
  assert.equal(agentSubs(p).length, 1, 'the new socket carries the agents subscription again');
});

// Deferred messages carry no working state and never enter keep-awake's Agent cache.
test('terminal timers request a terminal refresh without a rename or Agent state event', () => {
  const p = page();
  p.feed(); p.sock().up();
  p.agentFrame({ ws: 'w1', terminal: 't1', wakes: true });
  assert.deepEqual(p.log.wakes, [['w1', 't1']]);
  assert.deepEqual(p.log.events, []);
  assert.deepEqual(p.log.renames, []);
});

test('Agent→shell lifecycle requests a terminal refresh without a rename or Agent state event', () => {
  const p = page();
  p.feed(); p.sock().up();
  p.agentFrame({ ws: 'w1', terminal: 't1', terminalState: true });
  assert.deepEqual(p.log.terminalStates, [['w1', 't1']]);
  assert.deepEqual(p.log.events, []);
  assert.deepEqual(p.log.renames, []);
  assert.deepEqual(p.log.wakes, []);
});

test('a retired host and replaced subscription cannot backfill current Agent events', t => {
  const clients = { a: { hostID: 'a' }, b: { hostID: 'b' } };
  let focused = 'a';
  const p = pageEvents([{ file: 'agents-feed.js', names: ['agentEventsFeed'] }], { globals: {
    activeClient: () => clients[focused], activeHostID: () => focused, clientFor: client => client,
  } });
  const reads = [], events = [];
  const subscribe = host => p.agentEventsFeed({ client: clients[host], workspaces: () => ['w1'],
    read: ws => reads.push([host, ws]), onEvent: event => events.push([host, event.run, event.state]) });
  const first = subscribe('a'), socketA = p.sock(); socketA.up();
  const stale = p.subOf('agents');
  first.close(); focused = 'b';
  const second = subscribe('b'), socketB = p.sock(); socketB.up();
  for (let i = 0; i < 12; i++) socketA.receive({ src: 'agents', sub: stale, data: { ws: 'w1', run: 'old-host' } });
  socketB.receive({ src: 'agents', sub: p.subOf('agents'), data: { ws: 'w1', run: 'current', state: 'waiting' } });
  assert.deepEqual(events, [['b', 'current', 'waiting']]);
  second.close(); focused = 'a';
  const returned = subscribe('a'), current = p.subOf('agents');
  first.close(); // an old owner's cleanup must not unsubscribe its replacement
  socketA.receive({ src: 'agents', sub: stale, data: { ws: 'w1', run: 'old-subscription' } });
  socketA.receive({ src: 'agents', sub: current, data: { ws: 'w1', run: 'returned', state: 'waiting' } });
  assert.deepEqual(events, [['b', 'current', 'waiting'], ['a', 'returned', 'waiting']]);
  assert.deepEqual(reads, [['a', 'w1'], ['b', 'w1'], ['a', 'w1']]);
  returned.close(); p.advance(30000);
  assert.equal(p.coreFeeds.size, 0);
  assert.equal(p.eventsInfo().feeds.length, 0);
  t.diagnostic(JSON.stringify({ oldHostFrames: 12, oldSubscriptionFrames: 1, staleCallbacks: 0,
    currentWaitingCallbacks: events.length, reconnectReads: reads.length, feedsAfterClose: p.coreFeeds.size }));
});

test('the shared feed keeps background workspace waiting updates without idle polling', t => {
  const p = page(['w1', 'w2']), f = p.feed(); p.sock().up();
  for (let i = 0; i < 12; i++) p.agentFrame({ ws: i % 2 ? 'w1' : 'w2', run: `working-${i}` });
  p.agentFrame({ ws: 'w2', run: 'waiting-final', state: 'waiting' });
  p.advance(30000);
  assert.equal(agentSubs(p).length, 1);
  assert.deepEqual(p.log.reads, ['w1', 'w2']);
  assert.equal(p.log.events.length, 13);
  assert.deepEqual(p.log.events.at(-1), ['w2', 'waiting-final']);
  f.close(); p.agentFrame({ ws: 'w2', run: 'after-close' }); p.advance(30000);
  assert.equal(p.log.events.length, 13); assert.equal(p.coreFeeds.size, 0);
  t.diagnostic(JSON.stringify({ subscriptions: 1, workspaceInitialReads: 2, eventCallbacks: 13, idleReads: 0, callbacksAfterClose: 0 }));
});
