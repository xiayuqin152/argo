import test from 'node:test';
import assert from 'node:assert/strict';
import { pageEvents } from './events-harness.mjs';

class NoticeInbox {
  receive() {}
}

const noticeGlobals = {
  onCapsReady: (fn) => fn(),
  storageSlot: (key) => key,
  store: { get: () => [], set: () => {} },
};

for (const [file, path, inbox, extra] of [
  ['scheduled.js', '/api/scheduled/events', 'ScheduledNotices', { settingsCategories: [], register: () => {} }],
  ['automation.js', '/api/automation/events', 'AutomationNotices', {
    addSettingsSection: () => {}, setBlockHandoff: () => {}, queueMicrotask: (fn) => fn(),
    apiFor: () => ({ automationSettings: () => Promise.resolve({ failureFeedback: false }) }),
  }],
]) {
  test(`${file} reconnects its notice stream after BFCache restore without duplicate listeners`, () => {
    const p = pageEvents([{ file, names: [] }], { globals: { ...noticeGlobals, ...extra, [inbox]: NoticeInbox } });
    assert.deepEqual(p.sockets.map((s) => s.path), [path]);
    assert.equal(p.windowListenerCount('pagehide'), 1);
    assert.equal(p.windowListenerCount('pageshow'), 1);

    p.fireWindow('pageshow', { persisted: false });
    assert.equal(p.sockets.length, 1, 'an ordinary pageshow does not make another socket');

    for (let cycle = 0; cycle < 2; cycle++) {
      const previous = p.sock();
      p.fireWindow('pagehide');
      assert.equal(previous.closed, true);
      p.fireWindow('pageshow', { persisted: false });
      assert.equal(p.sockets.length, cycle + 1);
      p.fireWindow('pageshow', { persisted: true });
      assert.equal(p.sockets.length, cycle + 2);
      assert.equal(p.sock().path, path);
      p.fireWindow('pageshow', { persisted: true });
      assert.equal(p.sockets.length, cycle + 2, 'a live restored socket is reused');
    }
    assert.equal(p.windowListenerCount('pagehide'), 1);
    assert.equal(p.windowListenerCount('pageshow'), 1);
  });
}

test('debate restores its window feed after BFCache and resubscribes only once', () => {
  const p = pageEvents([{ file: 'debate.js', names: [] }], { globals: {
    onCapsReady: (fn) => fn(),
    refreshTabHeaders: () => {},
    tabHeaders: [],
    addPaneMenuItem: () => {},
    addSettingsSection: () => {},
    composerDraftTerminals: () => [],
    queueMicrotask: (fn) => fn(),
  } });
  assert.equal(p.eventsInfo().feeds.length, 1);
  p.sock().up();
  assert.equal(p.subscribes().length, 1);
  assert.equal(p.windowListenerCount('pageshow'), 2, 'events.js and debate.js each bind once');

  p.fireWindow('pageshow', { persisted: true });
  assert.equal(p.sockets.length, 1);
  assert.equal(p.subscribes().length, 1, 'an already live feed is not replaced');

  for (let cycle = 0; cycle < 2; cycle++) {
    const previous = p.sock();
    p.fireWindow('pagehide');
    assert.equal(p.eventsInfo().feeds.length, 0);
    previous.close(); // api.js closes every LiveSocket on pagehide.
    p.fireWindow('pageshow', { persisted: true });
    assert.equal(p.sockets.length, cycle + 2);
    assert.equal(p.eventsInfo().feeds.length, 1);
    p.sock().up();
    assert.equal(p.subscribes().length, 1);
    p.fireWindow('pageshow', { persisted: true });
    assert.equal(p.sockets.length, cycle + 2);
    assert.equal(p.subscribes().length, 1);
  }
  assert.equal(p.windowListenerCount('pagehide'), 1);
  assert.equal(p.windowListenerCount('pageshow'), 2);
});
