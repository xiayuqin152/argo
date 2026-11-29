#!/usr/bin/env node
// A local TCP delay proxy in front of loomd, for engines that have no CDP
// network emulation (Playwright WebKit) and to give Chromium the same model.
//
//   node web/dev/perf/delay-proxy.mjs --target 127.0.0.1:3432 --rtt 85
//   node web/dev/perf/delay-proxy.mjs --target 127.0.0.1:3432 --rtt-min 40 --rtt-max 280
//   node web/dev/perf/delay-proxy.mjs --target 127.0.0.1:3432 --rtt 0 --hold /api/health=2000
//
// Model: every forwarded chunk waits one one-way delay (RTT/2) before it is
// written to the other side, and a new upstream connection waits one full RTT
// before it is dialed (a browser connection setup is one round trip before any
// data). Chunks on one direction are released in order: a jittered delay is
// clamped to the previous release time, so TCP never reorders. This is a
// packet-level approximation, not a kernel qdisc: it has no bandwidth limit
// and no loss. The reported numbers say so.
//
// --hold PATH=MS adds MS to a request chunk that starts with `GET PATH`: a slow
// endpoint, as when loomd's health waits for a paused ptyd.
//
// Prints one JSON line with the listening port, then stays up until SIGTERM.
import net from 'node:net';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const target = opt('--target');
const rtt = opt('--rtt') === null ? null : Number(opt('--rtt'));
const rttMin = opt('--rtt-min') === null ? null : Number(opt('--rtt-min'));
const rttMax = opt('--rtt-max') === null ? null : Number(opt('--rtt-max'));
const quiet = argv.includes('--quiet');
const [holdPath, holdMs] = opt('--hold') ? [opt('--hold').split('=')[0], Number(opt('--hold').split('=')[1])] : [null, 0];
const held = (buf) => holdPath && buf.subarray(0, 8 + holdPath.length).toString('latin1').match(/^GET (\S+)/)?.[1]?.split('?')[0] === holdPath;
if (!target) { console.error('--target host:port is required'); process.exit(2); }
if (rtt === null && (rttMin === null || rttMax === null)) { console.error('use --rtt N or --rtt-min/--rtt-max'); process.exit(2); }
const [host, port] = target.includes(':') ? [target.slice(0, target.lastIndexOf(':')), Number(target.slice(target.lastIndexOf(':') + 1))] : [target, 80];

const oneWay = () => (rtt !== null ? rtt / 2 : rttMin / 2 + Math.random() * (rttMax - rttMin) / 2);
const dialDelay = () => (rtt !== null ? rtt : rttMin + Math.random() * (rttMax - rttMin));

// One direction: queue chunks with a release time, in order.
function delayedPipe(from, to, hold = false) {
  let queue = [];
  let timer = null;
  let releaseAt = 0;
  const flush = () => {
    timer = null;
    const now = performance.now();
    while (queue.length && queue[0].at <= now + 0.5) {
      const { buf } = queue.shift();
      if (!to.destroyed) to.write(buf);
    }
    schedule();
  };
  const schedule = () => {
    if (timer || !queue.length || to.destroyed) return;
    timer = setTimeout(flush, Math.max(0, queue[0].at - performance.now()));
  };
  from.on('data', (buf) => {
    const at = Math.max(performance.now() + oneWay() + (hold && held(buf) ? holdMs : 0), releaseAt);
    releaseAt = at;
    queue.push({ at, buf });
    // Local loopback; a huge queue means the reader is gone. Drop instead of
    // growing without bound.
    if (queue.length > 4096) queue.splice(0, queue.length - 4096);
    schedule();
  });
  from.on('end', () => { if (to.writable) to.end(); });
  from.on('error', () => to.destroy());
  to.on('error', () => from.destroy());
}

const live = new Set();
const server = net.createServer((client) => {
  live.add(client);
  client.on('close', () => live.delete(client));
  client.setNoDelay(true);
  const timer = setTimeout(() => {
    const up = net.connect({ host, port });
    up.setNoDelay(true);
    delayedPipe(client, up, true);
    delayedPipe(up, client);
    up.on('close', () => client.destroy());
    client.on('close', () => up.destroy());
    client.on('error', () => up.destroy());
    up.on('error', () => client.destroy());
  }, dialDelay());
  client.on('close', () => clearTimeout(timer));
  client.on('error', () => clearTimeout(timer));
});

server.listen(0, '127.0.0.1', () => {
  const { port: p } = server.address();
  if (!quiet) console.log(JSON.stringify({ proxy: `127.0.0.1:${p}`, target, rtt, rttMin, rttMax, holdPath, holdMs }));
});
const stop = () => {
  for (const s of live) s.destroy();
  server.close(() => process.exit(0));
  setTimeout(() => process.exit(0), 500).unref();
};
process.on('SIGTERM', stop);
process.on('SIGINT', stop);
