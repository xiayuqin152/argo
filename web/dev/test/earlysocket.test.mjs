// api.js early sockets (N2/N5 openEarly by path, N8 EarlySocket as `adopt`):
// a LiveSocket takes the socket instead of dialing and replays what it
// buffered, in order, one microtask later. node --test web/dev/test/earlysocket.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';

const made = [];
class FakeWS {
  static CONNECTING = 0; static OPEN = 1; static CLOSING = 2; static CLOSED = 3;
  constructor(url) { this.url = url; this.readyState = FakeWS.CONNECTING; this.closes = 0; made.push(this); }
  close() { this.closes++; this.readyState = FakeWS.CLOSED; }
  // server side
  up() { this.readyState = FakeWS.OPEN; this.onopen?.({}); }
  text(m) { this.onmessage?.({ data: JSON.stringify(m) }); }
  bytes(...b) { this.onmessage?.({ data: new Uint8Array(b).buffer }); }
  drop(code = 1006) { this.readyState = FakeWS.CLOSED; this.onclose?.({ code }); }
}
globalThis.WebSocket = FakeWS;
const { LiveSocket, EarlySocket, openEarly, earlySocketStats, terminalIoPath } = await import('../../js/api.js');
globalThis.location = { protocol: 'http:', host: 'loom.test' };
const { activeClient } = await import('../../js/host-client.js');
const wsURL = (path) => activeClient().wsUrl(path);

const tick = () => new Promise((r) => setImmediate(r));
function live(path, adopt) {
  const log = [];
  const s = new LiveSocket(path, {
    onOpen: () => log.push('open'),
    onText: (m) => log.push(m.type),
    onBinary: (b) => log.push([...b].join(',')),
    onState: (st) => log.push('state:' + st),
    client: activeClient(), adopt,
  });
  return { s, log };
}

test('the one URL and io path', () => {
  assert.equal(wsURL('/api/events'), 'ws://loom.test/api/events');
  assert.equal(terminalIoPath('t 1'), '/api/terminals/t%201/io?flow=1');
  assert.equal(terminalIoPath('t1', 42), '/api/terminals/t1/io?flow=1&since=42');
});

test('openEarly: the pane dialing the same path takes it with its backlog; a second open of the path is refused', async () => {
  made.length = 0;
  const before = earlySocketStats();
  const early = openEarly(terminalIoPath('t 1'));
  assert.equal(made[0].url, 'ws://loom.test/api/terminals/t%201/io?flow=1');
  assert.equal(openEarly(terminalIoPath('t 1')), null, 'one early socket per path');
  made[0].up(); made[0].text({ type: 'snapshot' }); made[0].bytes(1, 2);
  const { s, log } = live(() => terminalIoPath('t 1'));
  assert.equal(made.length, 1, 'no second dial');
  assert.deepEqual(log, ['state:connecting'], 'replay waits until the caller holds the socket');
  await tick();
  made[0].bytes(3);
  assert.deepEqual(log, ['state:connecting', 'state:open', 'open', 'snapshot', '1,2', '3']);
  early.close(); // the owner's cleanup after the switch drew
  assert.equal(made[0].closes, 0, 'a taken socket is not closed by its owner');
  assert.deepEqual(earlySocketStats(), { pending: 0, adopted: before.adopted + 1, dropped: before.dropped });
  s.close();
});

test('adopt: an EarlySocket wrapped after it opened (N8) is the first connection; reconnects dial the path', async () => {
  made.length = 0;
  const ws = new FakeWS('ws://loom.test/api/terminals/new/io?flow=1');
  ws.readyState = FakeWS.OPEN;
  const handoff = new EarlySocket(ws);
  ws.text({ type: 'snapshot' });
  const { s, log } = live(() => terminalIoPath('t2'), handoff);
  await tick();
  assert.deepEqual(log, ['state:connecting', 'state:open', 'open', 'snapshot']);
  assert.equal(made.length, 1, 'no dial for the first connection');
  ws.drop();
  assert.ok(log.includes('state:retry'));
  s.retry();
  assert.equal(made.at(-1).url, 'ws://loom.test/api/terminals/t2/io?flow=1', 'a reconnect dials the io path');
  s.close();
});

test('not taken: another path dials fresh; one that already ended is dropped, not replayed', async () => {
  made.length = 0;
  const early = openEarly(terminalIoPath('a'));
  const other = live(() => terminalIoPath('a', 42));
  assert.equal(made.length, 2, 'a resuming pane (since) dials its own stream');
  other.s.close();
  early.close();
  assert.equal(made[0].closes, 1, 'the unused early socket is closed');

  for (const make of [() => openEarly(terminalIoPath('b')), () => new EarlySocket(new FakeWS('ws://x/new'))]) {
    made.length = 0;
    const e = make();
    made[0].drop(4004);
    const { s, log } = live(terminalIoPath('b'), e.path === null ? e : null);
    await tick();
    assert.equal(made.length, 2, 'dialed fresh');
    assert.ok(!log.includes('state:gone') && !log.includes('state:retry'), 'the stale close is not replayed');
    made[1].up();
    assert.ok(log.includes('open'));
    s.close();
  }
});

test('a pane closed before the replay leaves no stream open', async () => {
  made.length = 0;
  openEarly(terminalIoPath('c'));
  made[0].up();
  const { s, log } = live(terminalIoPath('c'));
  s.close();
  await tick();
  assert.equal(made[0].readyState, FakeWS.CLOSED);
  assert.ok(!log.includes('open'), 'no handler ran after close');
  assert.equal(earlySocketStats().pending, 0);
});
