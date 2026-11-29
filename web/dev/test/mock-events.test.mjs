// The dev mock's window socket answers a refused page message the way loomd
// does (internal/events): the error frame names the message by its id.
import test from 'node:test';
import assert from 'node:assert/strict';
import { EventEmitter } from 'node:events';
import { serveEvents } from '../mock-events.mjs';

test('a page message for a workspace the feed no longer names is refused by its id', () => {
  const window = new EventEmitter();
  const out = [];
  window.sendJSON = (m) => out.push(m);
  const got = [];
  serveEvents(window, { bridge: (conn) => { conn.on('text', (t) => got.push(t)); conn.sendJSON({ type: 'windows', windows: [] }); } });
  window.emit('text', JSON.stringify({ type: 'subscribe', src: 'bridge', ws: 'B', sub: 1 }));
  window.emit('text', JSON.stringify({ src: 'bridge', ws: 'B', id: 6, data: { type: 'open' } }));
  window.emit('text', JSON.stringify({ src: 'bridge', ws: 'A', id: 7, data: { type: 'open' } }));
  assert.deepEqual(got, ['{"type":"open"}']);
  assert.deepEqual(out.at(-1), { src: 'bridge', ws: 'A', type: 'error', code: 'stale', id: 7, error: '订阅已变化，消息没有送达' });
});
