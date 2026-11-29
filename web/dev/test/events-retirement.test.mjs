// Drive only this fixture's host, page and retry events; no server or browser.
import test from 'node:test';
import assert from 'node:assert/strict';
import { pageEvents } from './events-harness.mjs';

function target() {
  const listeners = new Map();
  return {
    on(name, fn) {
      if (!listeners.has(name)) listeners.set(name, new Set());
      const set = listeners.get(name); set.add(fn);
      return () => set.delete(fn);
    },
    off(name, fn) { listeners.get(name)?.delete(fn); },
    emit(name, event) { for (const fn of [...(listeners.get(name) || [])]) fn(event); },
    count(name) { return listeners.get(name)?.size || 0; },
  };
}

function page(extra = []) {
  let focused = 'a';
  const bus = target(), window = target();
  const host = (ref) => typeof ref === 'string' ? { hostID: ref } : ref;
  const p = pageEvents(extra, { globals: {
    bus,
    window: { addEventListener: window.on, removeEventListener: window.off },
    activeClient: () => host(focused), activeHostID: () => focused, clientFor: host,
  } });
  return {
    ...p, bus, window,
    focus: (id) => { focused = id; },
    listenerCounts: () => ({ pageshow: window.count('pageshow'), manual: bus.count('manual-reconnect') }),
  };
}

test('Agent feed cleanup after retirement cannot recreate the old host bus', () => {
  const p = page([{ file: 'agents-feed.js', names: ['agentEventsFeed'] }]);
  const feed = p.agentEventsFeed({ workspaces: () => ['w1'], read: () => {} });
  const retiredSocket = p.sock(); retiredSocket.up();
  assert.equal(p.hostBuses.has('a'), true);
  assert.deepEqual(p.listenerCounts(), { pageshow: 1, manual: 1 });

  // moveToHost retires the event bus before agents.retireHost closes this feed.
  p.retireEvents('a');
  assert.equal(retiredSocket.closed, true);
  assert.equal(p.hostBuses.has('a'), false);
  assert.deepEqual(p.listenerCounts(), { pageshow: 0, manual: 0 });
  feed.close();
  assert.equal(p.hostBuses.has('a'), false, 'late cleanup must not recreate the retired host bus');
  assert.deepEqual(p.listenerCounts(), { pageshow: 0, manual: 0 }, 'late cleanup must not reinstall retired host listeners');

  const count = p.sockets.length;
  p.window.emit('pageshow', { persisted: true });
  p.bus.emit('manual-reconnect');
  p.advance(60_000);
  assert.equal(p.sockets.length, count, 'the retired host stays closed after page and retry events');
  assert.equal(p.hostBuses.has('a'), false);
});

test('retiring and revisiting hosts releases both page and manual reconnect listeners', () => {
  const p = page();
  for (let i = 0; i < 18; i++) {
    const host = i % 2 ? 'b' : 'a';
    p.focus(host);
    p.subscribeFeed('ui', 'same', {}, { core: true });
    p.sock().up();
    p.retireEvents(host);
    assert.equal(p.sock().closed, true);
    assert.equal(p.coreFeeds.size, 0, 'retirement releases status-bar ownership');
  }
  assert.deepEqual(p.listenerCounts(), { pageshow: 0, manual: 0 }, 'retired host listeners must be removed');
  const count = p.sockets.length;
  p.window.emit('pageshow', { persisted: true });
  p.bus.emit('manual-reconnect');
  p.advance(60_000);
  assert.equal(p.sockets.length, count, 'retired hosts stay closed after page and retry events');
});

test('retiring one host preserves the other host retries and page restoration exactly once', () => {
  const p = page();
  p.subscribeFeed('ui', 'same', {}, { core: true });
  const a = p.sock(); a.up(); p.fail('ui', 'same', 'overflow');
  p.focus('b');
  p.subscribeFeed('ui', 'same', {}, { core: true });
  const b = p.sock(); b.up(); p.fail('ui', 'same', 'overflow');
  const retiredSent = a.sent.length;
  p.retireEvents('a');
  assert.deepEqual(p.listenerCounts(), { pageshow: 1, manual: 1 }, 'only the live host owns listeners');
  assert.equal(p.coreFeeds.size, 1);
  p.advance(1000);
  assert.equal(a.sent.length, retiredSent, 'the retired host retry timer was cancelled');
  assert.equal(p.subscribes(b).length, 2, 'the live host still retries once');

  p.fail('ui', 'same', 'overflow'); p.advance(2000);
  p.fail('ui', 'same', 'overflow');
  assert.equal(p.eventsInfo().feeds[0].exhausted, true);
  const before = p.subscribes(b).length;
  p.bus.emit('manual-reconnect');
  assert.equal(p.subscribes(b).length, before + 1, 'manual retry still restores the live feed');

  // api.js closes the socket on pagehide; only a persisted pageshow restores it.
  b.close();
  p.window.emit('pageshow', { persisted: false });
  assert.equal(p.sockets.length, 2);
  for (let i = 0; i < 12; i++) p.window.emit('pageshow', { persisted: true });
  assert.equal(p.sockets.length, 3, 'restoration creates one replacement transport');
  const restored = p.sock(); restored.up();
  assert.equal(p.subscribes(restored).length, 1);
  assert.deepEqual(p.listenerCounts(), { pageshow: 1, manual: 1 });

  p.retireEvents('b');
  assert.deepEqual(p.listenerCounts(), { pageshow: 0, manual: 0 });
  assert.equal(p.coreFeeds.size, 0);
  p.advance(60_000);
  assert.equal(a.sent.length, retiredSent);
  assert.equal(restored.closed, true);
});
