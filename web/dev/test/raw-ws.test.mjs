import test from 'node:test';
import assert from 'node:assert/strict';
import net from 'node:net';
import { RawWebSocket } from '../raw-ws.mjs';

test('WebSocket preserves fragmented binary messages around ping and text frames', async (t) => {
  const server = net.createServer((socket) => {
    socket.once('data', () => {
      socket.write('HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n');
      // A binary message split across three frames, with a ping in between.
      socket.write(Buffer.from([0x02, 2, 0, 255, 0x89, 1, 42, 0x00, 1, 128, 0x80, 1, 7]));
      socket.write(Buffer.from([0x01, 2, 0x68, 0x69, 0x80, 1, 0x21]));
    });
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const ws = new RawWebSocket(`ws://127.0.0.1:${server.address().port}/`);
  t.after(() => { ws.close(); server.close(); });
  const binary = [];
  const text = await new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error('message timeout')), 2000);
    ws.onbinary = (bytes) => binary.push(bytes);
    ws.onmessage = (e) => { clearTimeout(timer); resolve(e.data); };
  });
  assert.deepEqual(binary, [Buffer.from([0, 255, 128, 7])]);
  assert.equal(text, 'hi!');
});

test('WebSocket sends binary input as a masked binary frame', async (t) => {
  let received;
  const done = new Promise((resolve) => { received = resolve; });
  const server = net.createServer((socket) => {
    socket.once('data', () => {
      socket.write('HTTP/1.1 101 Switching Protocols\r\n\r\n');
      socket.once('data', received);
    });
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const ws = new RawWebSocket(`ws://127.0.0.1:${server.address().port}/`);
  t.after(() => { ws.close(); server.close(); });
  ws.onopen = () => ws.sendBinary(Buffer.from([0, 255, 65]));
  const bytes = await done;
  assert.equal(bytes[0], 0x82);
  assert.equal(bytes[1], 0x83);
  assert.deepEqual(Buffer.from([bytes[6] ^ bytes[2], bytes[7] ^ bytes[3], bytes[8] ^ bytes[4]]), Buffer.from([0, 255, 65]));
});
