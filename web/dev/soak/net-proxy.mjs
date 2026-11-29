// A loopback TCP proxy with a fixed one-way latency plus jitter, and an
// outage switch. The page talks to loomd through it, so every HTTP request and
// every WebSocket frame sees the same 85 ms ± jitter that a remote dev box
// adds. Chromium's Network.emulateNetworkConditions does not delay an existing
// WebSocket, and WebKit has no equivalent; a real TCP hop is engine-neutral.
//
// Delay is applied per chunk but the timeline is monotonic, so bytes from one
// direction never overtake each other.

import net from 'node:net';
import { Rng } from './rng.mjs';

export class LatencyProxy {
  constructor({ targetPort, targetHost = '127.0.0.1', latencyMs = 85, jitterMs = 20, seed = 1 }) {
    this.targetPort = targetPort;
    this.targetHost = targetHost;
    this.latencyMs = latencyMs;
    this.jitterMs = jitterMs;
    this.rng = new Rng(seed);
    this.down = false;
    this.sockets = new Set();
    this.timers = new Set();
    this.closed = false;
    this.connections = 0;
    this.server = net.createServer((client) => this.onClient(client));
  }

  get port() { return this.server.address()?.port || 0; }

  listen() {
    return new Promise((resolve, reject) => {
      this.server.once('error', reject);
      this.server.listen(0, '127.0.0.1', () => {
        this.server.removeListener('error', reject);
        resolve(this);
      });
    });
  }

  onClient(client) {
    if (this.down || this.closed) { client.destroy(); return; }
    this.connections++;
    const upstream = net.connect(this.targetPort, this.targetHost);
    this.sockets.add(client);
    this.sockets.add(upstream);
    const drop = () => {
      for (const s of [client, upstream]) { this.sockets.delete(s); try { s.destroy(); } catch { /* gone */ } }
    };
    client.on('error', drop);
    upstream.on('error', drop);
    client.on('close', drop);
    upstream.on('close', drop);
    this.pipeDelayed(client, upstream);
    this.pipeDelayed(upstream, client);
  }

  pipeDelayed(src, dst) {
    // Strict FIFO with a per-chunk wait. A chunk may not overtake an earlier
    // one even when the random jitter would make it due sooner: timer rounding
    // used to let a CSS header and body swap under load, which the browser
    // reports as "Could not parse HTTP response".
    const queue = [];
    let pumping = false;
    let ended = false;
    const pump = async () => {
      if (pumping) return;
      pumping = true;
      try {
        while (queue.length) {
          const item = queue[0];
          const wait = item.at - performance.now();
          if (wait > 0) await new Promise((r) => setTimeout(r, wait));
          queue.shift();
          if (this.closed || this.down || dst.destroyed) return;
          dst.write(item.chunk);
        }
        if (ended && !dst.destroyed && dst.writable) dst.end();
      } finally { pumping = false; }
    };
    src.on('data', (chunk) => {
      queue.push({ chunk, at: performance.now() + this.latency() });
      void pump();
    });
    src.on('end', () => { ended = true; void pump(); });
  }

  latency() {
    const j = this.jitterMs ? (this.rng.float() * 2 - 1) * this.jitterMs : 0;
    return Math.max(1, this.latencyMs + j);
  }

  later(fn, at) {
    const timer = setTimeout(() => {
      this.timers.delete(timer);
      if (!this.closed) fn();
    }, Math.max(0, at - performance.now()));
    this.timers.add(timer);
  }

  // A Mac sleep / Wi-Fi drop: every established connection dies and new ones
  // are refused until restore().
  cut() {
    this.down = true;
    for (const s of this.sockets) { try { s.destroy(); } catch { /* gone */ } }
    this.sockets.clear();
    for (const t of this.timers) clearTimeout(t);
    this.timers.clear();
  }

  restore() { this.down = false; }

  close() {
    this.closed = true;
    this.cut();
    return new Promise((resolve) => this.server.close(() => resolve()));
  }
}
