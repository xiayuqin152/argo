import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import vm from 'node:vm';

const changes = 'chat.changes';

async function windowFeed() {
  const active = new Map(), opened = [], closed = [];
  const stubs = {
    './caps.js': { CAP: { chatChanges: changes }, hasCap: name => name === changes },
    './host-client.js': {
      activeHostID: () => 'one',
      clientFor: hostID => ({ hostID }),
      hostDirectory: () => ({ get: id => ({ capabilities: id === 'two' ? [changes] : [] }) }),
    },
    './events.js': {
      subscribeFeed(src, ws, params, handlers) {
        assert.equal(src, 'chat');
        assert.equal(ws, '');
        const feed = { ...handlers, params: structuredClone(params) };
        opened.push(feed);
        active.set(handlers.client.hostID, feed);
        return feed;
      },
      unsubscribeFeed(src, feed) {
        assert.equal(src, 'chat');
        assert.equal(active.get(feed.client.hostID), feed);
        active.delete(feed.client.hostID);
        closed.push(feed);
      },
    },
  };
  const context = vm.createContext({ queueMicrotask });
  const code = await fs.readFile(new URL('../../js/chat-changes.js', import.meta.url), 'utf8');
  const mod = new vm.SourceTextModule(code, { context });
  await mod.link(name => {
    const deps = stubs[name];
    return new vm.SyntheticModule(Object.keys(deps), function () {
      for (const [key, value] of Object.entries(deps)) this.setExport(key, value);
    }, { context });
  });
  await mod.evaluate();
  return { active, opened, closed, sync: mod.namespace.syncChatFeed };
}

function pane(hostID, id = 'a') {
  return {
    p: { hostID, ws: 'ws', id },
    mode: 'latest', identity: { session: 's' }, source: 'file', transcriptSize: 100,
    changes: 0, canPoll() { return !this.hidden; }, isDead() { return this.dead; },
    transcriptChanged() { this.changes++; },
  };
}

test('one window batches visible splits by host and only wakes the affected terminals', async () => {
  const { sync, active, opened, closed } = await windowFeed();
  const a = pane('one'), b = pane('one', 'b'), other = pane('two'), legacy = pane('old');
  [a, b, other, legacy].forEach(sync);
  await Promise.resolve();
  assert.equal(opened.length, 2);
  assert.deepEqual(active.get('one').params.terminals, ['a', 'b'].map(id => ({ ws: 'ws', id, session: 's', size: 100 })));
  active.get('one').onData(['a', 'a', 'unexpected']);
  assert.deepEqual([a.changes, b.changes, other.changes, legacy.changes], [1, 0, 0, 0]);
  active.get('two').onData(['a']);
  assert.deepEqual([a.changes, other.changes], [1, 1]);
  a.transcriptSize = 200;
  [a, b, other].forEach(sync);
  await Promise.resolve();
  assert.equal(opened.length, 2, 'normal appends do not rebind the socket');
  b.mode = 'history';
  sync(b);
  await Promise.resolve();
  assert.deepEqual(active.get('one').params.terminals, [{ ws: 'ws', id: 'a', session: 's', size: 200 }]);
  a.hidden = true;
  sync(a);
  await Promise.resolve();
  assert.equal(closed.length, 1);
  assert.deepEqual([...active.keys()], ['two']);
  other.dead = true;
  sync(other);
  await Promise.resolve();
  assert.equal(active.size, 0);
});

test('a first transcript, changed file or switched session refreshes the registration once', async () => {
  const { sync, opened, active } = await windowFeed();
  const chat = pane('one');
  chat.transcriptSize = 0;
  chat.freshTranscript = true;
  sync(chat);
  await Promise.resolve();
  assert.equal(opened.length, 1);
  chat.transcriptSize = 42;
  chat.freshTranscript = false;
  sync(chat);
  await Promise.resolve();
  assert.equal(opened.length, 2, 'retry after first write even if the source did not change');
  chat.source = 'replacement';
  sync(chat);
  await Promise.resolve();
  assert.equal(opened.length, 3);
  chat.identity = { session: 'next' };
  sync(chat);
  await Promise.resolve();
  assert.equal(active.get('one').params.terminals[0].session, 'next');
  for (const field of ['clearedSession', 'waiting', 'dead', 'hidden']) {
    chat[field] = true;
    sync(chat);
    await Promise.resolve();
    assert.equal(active.size, 0, field);
    chat[field] = false;
    sync(chat);
    await Promise.resolve();
    assert.equal(active.size, 1);
  }
  chat.identity = null;
  sync(chat);
  await Promise.resolve();
  assert.equal(active.size, 0);
});

test('a pane opened and closed in the same layout pass leaves no subscription', async () => {
  const { sync, opened, closed } = await windowFeed();
  const chat = pane('one');
  sync(chat);
  chat.hidden = true;
  sync(chat);
  await Promise.resolve();
  assert.equal(opened.length + closed.length, 0);
});
