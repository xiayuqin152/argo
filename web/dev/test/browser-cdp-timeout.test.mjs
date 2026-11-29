// A stuck upstream (DevTools HTTP endpoint or WebSocket handshake that accepts
// but never answers) must fail the test by name, not hang it. Each case here
// points the real client at such an upstream and asserts a bounded failure.
import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import net from 'node:net';
import { connectPage, connectNewPage, connectTarget } from '../cdp.mjs';

// A server that accepts requests and never writes a byte back.
async function stuckHTTP() {
  const sockets = new Set();
  const srv = http.createServer(() => { /* never respond */ });
  srv.on('connection', (s) => { sockets.add(s); s.on('close', () => sockets.delete(s)); });
  await new Promise((resolve, reject) => { srv.once('error', reject); srv.listen(0, '127.0.0.1', resolve); });
  return {
    port: srv.address().port,
    close: () => new Promise((resolve) => { for (const s of sockets) s.destroy(); srv.close(resolve); }),
  };
}

// A TCP server that accepts the connection but never completes a WebSocket
// handshake (the client's onopen never fires).
async function stuckWebSocket() {
  const sockets = new Set();
  const srv = net.createServer((s) => { sockets.add(s); s.on('close', () => sockets.delete(s)); });
  await new Promise((resolve, reject) => { srv.once('error', reject); srv.listen(0, '127.0.0.1', resolve); });
  return {
    port: srv.address().port,
    close: () => new Promise((resolve) => { for (const s of sockets) s.destroy(); srv.close(resolve); }),
  };
}

const elapsed = async (fn) => { const t = Date.now(); await fn(); return Date.now() - t; };

test('connectPage fails when /json/list accepts but never answers', { timeout: 20000 }, async () => {
  const upstream = await stuckHTTP();
  try {
    let error;
    const ms = await elapsed(() => connectPage(upstream.port).catch((e) => { error = e; }));
    assert.ok(error, '连接必须失败，不能一直等待');
    assert.match(error.message, /Chrome 调试目标列表/);
    assert.match(error.message, /5000 ms 内无响应/);
    assert.ok(ms < 15000, `必须在 5 s 左右失败，实际 ${ms} ms`);
  } finally {
    await upstream.close();
  }
});

test('connectNewPage fails when /json/new accepts but never answers', { timeout: 20000 }, async () => {
  const upstream = await stuckHTTP();
  try {
    await assert.rejects(connectNewPage(upstream.port), /新建页面：5000 ms 内无响应/);
  } finally {
    await upstream.close();
  }
});

test('connectTarget fails when the WebSocket handshake never completes', { timeout: 25000 }, async () => {
  const upstream = await stuckWebSocket();
  try {
    let error;
    const ms = await elapsed(() => connectTarget(`ws://127.0.0.1:${upstream.port}/devtools/page/stuck`).catch((e) => { error = e; }));
    assert.ok(error, 'CDP 连接必须失败，不能一直等待 onopen');
    assert.match(error.message, /CDP 连接/);
    assert.match(error.message, /10000 ms 内无响应/);
    assert.ok(ms < 20000, `必须在 10 s 左右失败，实际 ${ms} ms`);
  } finally {
    await upstream.close();
  }
});
