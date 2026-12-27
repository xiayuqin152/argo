// U049: at most three automatic attempts, then a manual retry. Exponential
// waits (1 s, 2 s) while the cycle is running; passive wake may skip a wait
// but cannot refill the budget. node --test web/dev/test/reconnect.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { ReconnectCycle, MAX_RECONNECT_FAILURES, STABLE_CONNECTION_MS, reconnectDelay, connectionSummary } from '../../js/reconnect-policy.js';
import { loadTerminalList } from '../../js/workspace-load.js';
import { client as hostClient } from '../../js/host-client.js';

test('reconnect cycle: three automatic failures, 1 s then 2 s, then stopped', () => {
  const c = new ReconnectCycle();
  assert.equal(c.maxFailures, MAX_RECONNECT_FAILURES);
  assert.deepEqual(c.recordFailure(), { failures: 1, max: 3, exhausted: false, delay: 1000 });
  assert.deepEqual(c.recordFailure(), { failures: 2, max: 3, exhausted: false, delay: 2000 });
  assert.deepEqual(c.recordFailure(), { failures: 3, max: 3, exhausted: true, delay: null });
  assert.equal(c.isExhausted, true);
  assert.deepEqual(c.recordFailure(), { failures: 3, max: 3, exhausted: true, delay: null }, 'a fourth failure stays stopped');
  c.reset();
  assert.equal(c.isExhausted, false);
  assert.deepEqual(c.recordFailure(), { failures: 1, max: 3, exhausted: false, delay: 1000 });
  c.refundFailure();
  assert.equal(c.failureCount, 0);
  assert.equal(MAX_RECONNECT_FAILURES, 3);
});

test('terminal list loader stops after three failures; success resets the cycle', async () => {
  let calls = 0;
  const sleeps = [];
  const retries = [];
  const down = await loadTerminalList({
    wsId: 'w',
    fetchList: async () => { calls += 1; const e = new Error('offline'); e.status = 0; throw e; },
    isCurrent: () => true,
    onRetry: (x) => retries.push(x.failures),
    sleep: async (ms) => { sleeps.push(ms); },
  });
  assert.equal(calls, 3);
  assert.equal(down.state, 'failed');
  assert.equal(down.exhausted, true);
  assert.equal(down.failures, 3);
  assert.equal(down.max, 3);
  assert.deepEqual(retries, [1, 2, 3]);
  assert.deepEqual(sleeps, [1000, 2000], 'no wait before the terminal stop');

  let secondCalls = 0;
  const second = await loadTerminalList({
    wsId: 'w',
    fetchList: async () => { secondCalls += 1; if (secondCalls < 3) throw Object.assign(new Error('offline'), { status: 0 }); return []; },
    isCurrent: () => true,
    sleep: async () => {},
  });
  assert.equal(secondCalls, 3);
  assert.equal(second.state, 'ready');
  assert.deepEqual(second.list, []);
  assert.equal(second.failures, 0);
});

test('boot mode returns after each attempt and stops on the third', async () => {
  let calls = 0;
  const cycle = new ReconnectCycle();
  const first = await loadTerminalList({
    wsId: 'w', cycle,
    fetchList: async () => { calls += 1; throw Object.assign(new Error('offline'), { status: 0 }); },
    isCurrent: () => true, sleep: async () => {}, stopAfterFailure: true,
  });
  assert.equal(calls, 1);
  assert.equal(first.state, 'retry');
  assert.equal(first.failures, 1);
  assert.equal(first.delay, 1000);
  const second = await loadTerminalList({
    wsId: 'w', cycle,
    fetchList: async () => { calls += 1; throw Object.assign(new Error('offline'), { status: 0 }); },
    isCurrent: () => true, sleep: async () => {}, stopAfterFailure: true,
  });
  assert.equal(second.state, 'retry');
  assert.equal(second.delay, 2000);
  const third = await loadTerminalList({
    wsId: 'w', cycle,
    fetchList: async () => { calls += 1; throw Object.assign(new Error('offline'), { status: 0 }); },
    isCurrent: () => true, sleep: async () => {}, stopAfterFailure: true,
  });
  assert.equal(calls, 3);
  assert.equal(third.state, 'failed');
  assert.equal(third.exhausted, true);
  assert.equal(third.failures, 3);
});

test('terminal list loader: permanent 403 stops immediately on the first failure', async () => {
  let calls = 0;
  const res = await loadTerminalList({
    wsId: 'w',
    fetchList: async () => { calls += 1; const e = new Error('forbidden'); e.status = 403; throw e; },
    isCurrent: () => true, sleep: async () => { throw new Error('must not retry'); },
  });
  assert.equal(calls, 1);
  assert.equal(res.state, 'failed');
  assert.equal(res.failures, 0, 'a permanent error does not consume the automatic budget');
  assert.equal(res.exhausted, false);
});

// ---- LiveSocket with fake transport and fake clock -----------------------
const original = {
  window: globalThis.window, document: globalThis.document, location: globalThis.location, WebSocket: globalThis.WebSocket,
  setTimeout: globalThis.setTimeout, clearTimeout: globalThis.clearTimeout,
};
const windowListeners = new Map();
const documentListeners = new Map();
const timers = [];
let now = 0;
class FakeSocket {
  static OPEN = 1; static CONNECTING = 0; static CLOSED = 3;
  constructor(url) { this.url = url; this.readyState = FakeSocket.CONNECTING; FakeSocket.all.push(this); }
  open() { if (this.readyState === FakeSocket.CLOSED) return; this.readyState = FakeSocket.OPEN; this.onopen?.(); }
  fail(code = 1006, reason = '') { if (this.readyState === FakeSocket.CLOSED) return; this.readyState = FakeSocket.CLOSED; this.onclose?.({ code, reason }); }
  close() { this.readyState = FakeSocket.CLOSED; }
  send() {}
}
FakeSocket.all = [];
function advance(ms) {
  const end = now + ms;
  for (;;) {
    timers.sort((a, b) => a.at - b.at);
    const t = timers[0];
    if (!t || t.at > end) break;
    timers.shift();
    now = t.at;
    if (!t.cleared) t.fn();
  }
  now = end;
}
function resetTimers() { timers.length = 0; now = 0; FakeSocket.all = []; }

globalThis.location = { protocol: 'http:', host: '127.0.0.1:9999' };
globalThis.setTimeout = (fn, ms = 0) => { const t = { fn, at: now + Math.max(0, ms), cleared: false }; timers.push(t); return t; };
globalThis.clearTimeout = (t) => { if (t) t.cleared = true; };
globalThis.WebSocket = FakeSocket;
globalThis.window = {
  addEventListener: (ev, fn) => { if (!windowListeners.has(ev)) windowListeners.set(ev, []); windowListeners.get(ev).push(fn); },
  loomNative: {},
};
globalThis.document = {
  visibilityState: 'visible',
  addEventListener: (ev, fn) => { if (!documentListeners.has(ev)) documentListeners.set(ev, []); documentListeners.get(ev).push(fn); },
};
function dispatchDom(ev) { for (const fn of windowListeners.get(ev) || []) fn({}); }
function dispatchDoc(ev) { for (const fn of documentListeners.get(ev) || []) fn({}); }
function native(ev) { for (const fn of windowListeners.get(ev) || []) fn({ detail: ev === 'loom:native' ? arguments[1] : undefined }); }
function dispatchNative(detail) { for (const fn of windowListeners.get('loom:native') || []) fn({ detail }); }
let api = null;
async function apiModule() {
  if (!api) api = await import(`../../js/api.js?${Date.now()}`);
  api.closeAllSockets();
  resetTimers();
  return api;
}

test('LiveSocket: three automatic failures stop; passive events skip waits but never refill the budget', async () => {
  const api = await apiModule();
  const states = [];
  const s = new api.LiveSocket('/api/test', { client: hostClient('self'), core: true, onState: (state, info) => states.push([state, info?.failures, info?.delay]) });
  const failCurrent = () => FakeSocket.all.at(-1).fail();
  failCurrent();
  assert.equal(api.connectionDetail().state, 'retry');
  assert.equal(api.connectionDetail().delay, 1000);
  advance(999);
  assert.equal(FakeSocket.all.length, 1);
  // online during the cycle skips the remaining wait but does not reset count.
  dispatchDom('online');
  assert.equal(FakeSocket.all.length, 2, 'online retries immediately while the cycle is running');
  assert.equal(api.connectionDetail().failures, 1, 'online does not refill the 3-attempt budget');
  FakeSocket.all.at(-1).fail();
  assert.equal(api.connectionDetail().delay, 2000);
  dispatchDoc('visibilitychange');
  assert.equal(FakeSocket.all.length, 3, 'visible skips the second wait');
  assert.equal(api.connectionDetail().failures, 2);
  dispatchDom('focus');
  assert.equal(FakeSocket.all.length, 3, 'focus does not open a second attempt while one is connecting');
  FakeSocket.all.at(-1).fail();
  assert.equal(api.connectionDetail().state, 'stopped');
  assert.equal(api.connectionDetail().failures, 3);
  assert.equal(api.connectionDetail().max, 3);
  assert.equal(s.state, 'exhausted');
  const stoppedAt = FakeSocket.all.length;
  advance(60_000);
  dispatchDom('online');
  dispatchDoc('visibilitychange');
  dispatchDom('focus');
  assert.equal(FakeSocket.all.length, stoppedAt, 'online/visible/focus never revive an exhausted cycle');
  // Manual retry is the only recovery and starts a fresh cycle.
  assert.equal(api.retryAllSockets(), true);
  assert.equal(FakeSocket.all.length, stoppedAt + 1);
  assert.equal(api.connectionDetail().failures, 0);
  assert.equal(s.state, 'connecting');
});

test('LiveSocket: a socket stuck connecting is closed after 10 s and spends one of the three attempts', async () => {
  const api = await apiModule();
  assert.equal(api.WS_CONNECT_TIMEOUT_MS, 10000);
  const s = new api.LiveSocket('/api/stuck', { client: hostClient('self'), core: true });
  assert.equal(FakeSocket.all.length, 1);
  const first = FakeSocket.all[0];
  advance(9999);
  assert.equal(first.readyState, FakeSocket.CONNECTING, 'still connecting just before the window');
  assert.equal(FakeSocket.all.length, 1);
  advance(1);
  assert.equal(first.readyState, FakeSocket.CLOSED, 'the half-dead socket was closed');
  assert.equal(api.connectionDetail().failures, 1, 'the connect timeout counts toward the 3-attempt budget');
  assert.equal(api.connectionDetail().state, 'retry');
  assert.equal(api.connectionDetail().delay, 1000);
  advance(1000);
  assert.equal(FakeSocket.all.length, 2, 'the existing retry path opened a fresh socket');
  advance(10000);
  assert.equal(api.connectionDetail().failures, 2);
  assert.equal(api.connectionDetail().delay, 2000);
  advance(2000);
  assert.equal(FakeSocket.all.length, 3);
  advance(10000);
  assert.equal(s.state, 'exhausted');
  assert.equal(FakeSocket.all.length, 3, 'the third timeout stops the automatic cycle');
  advance(60000);
  assert.equal(FakeSocket.all.length, 3, 'no attempt after the budget is spent');
});

test('LiveSocket: an open before 10 s cancels the connect timeout', async () => {
  const api = await apiModule();
  new api.LiveSocket('/api/opens', { client: hostClient('self') });
  const sock = FakeSocket.all[0];
  advance(9000);
  sock.open();
  advance(60000);
  assert.equal(sock.readyState, FakeSocket.OPEN, 'a completed handshake is never closed by the connect timer');
  assert.equal(FakeSocket.all.length, 1, 'and it opens no extra socket');
});

test('LiveSocket: onReconnect fires only after an opened socket lost transport and came back', async () => {
  const api = await apiModule();
  let reconnects = 0;
  const s = new api.LiveSocket('/api/events', { client: hostClient('self'), core: true, onReconnect: () => { reconnects += 1; } });
  FakeSocket.all[0].open();
  assert.equal(reconnects, 0, 'first open is not a reconnect');
  FakeSocket.all[0].fail();
  advance(1000);
  FakeSocket.all.at(-1).open();
  assert.equal(reconnects, 1, 'failed-then-opened socket reports the reconnect once');
  FakeSocket.all.at(-1).fail();
  s.wake(); // skips the wait; budget stays at 2
  FakeSocket.all.at(-1).open();
  assert.equal(reconnects, 2, 'wake-triggered reconnect still reports the reconnect');
  assert.equal(s.cycle.failures, 2, 'wake did not refill the budget');
  const fresh = new api.LiveSocket('/api/other', { client: hostClient('self'), onReconnect: () => { reconnects += 1; } });
  FakeSocket.all.at(-1).open();
  assert.equal(reconnects, 2, 'a new socket is not a reconnect');
  fresh.close();
});

test('LiveSocket: permanent 4003/4004 is gone and cannot be manually revived', async () => {
  const api = await apiModule();
  new api.LiveSocket('/api/other', { client: hostClient('self'), core: true });
  FakeSocket.all[0].open();
  const s = new api.LiveSocket('/api/gone', { client: hostClient('self'), core: true });
  FakeSocket.all[1].fail(4004);
  // A terminal that ended is not a lost link: the status bar stays as it was.
  assert.equal(api.connection(), 'ok');
  FakeSocket.all.shift();
  assert.equal(FakeSocket.all.length, 1);
  advance(60_000);
  assert.equal(FakeSocket.all.length, 1);
  assert.equal(s.retry(), false);
  assert.equal(api.retryAllSockets(), false);
  assert.equal(FakeSocket.all.length, 1);
});

test('LiveSocket: a feature socket retrying never changes the argo connection state (#2)', async () => {
  const api = await apiModule();
  new api.LiveSocket('/api/core', { client: hostClient('self'), core: true });
  FakeSocket.all[0].open();
  assert.equal(api.connectionDetail().state, 'ok');
  const states = [];
  const watchSock = new api.LiveSocket('/api/feature', { client: hostClient('self'), onState: (state) => states.push(state) });
  for (let i = 0; i < 3; i++) { FakeSocket.all.at(-1).fail(); if (i < 2) advance(reconnectDelay(i + 1)); }
  assert.equal(states.filter((x) => x === 'retry').length, 2);
  assert.equal(states.at(-1), 'exhausted');
  const stoppedAt = FakeSocket.all.length;
  advance(60_000);
  assert.equal(FakeSocket.all.length, stoppedAt, 'the feature socket stops after three failures');
  assert.equal(api.connection(), 'ok', 'status bar keeps 已连接');
  assert.equal(api.connectionDetail().state, 'ok');
  assert.equal(api.connectionDetail().failures, 0);
  // A core socket failure still shows retry and keeps its own schedule.
  FakeSocket.all[0].fail();
  assert.equal(api.connectionDetail().state, 'retry');
  assert.equal(watchSock.state, 'exhausted');
});

test('LiveSocket: only a recovering core socket reads as 正在重连; a first attempt is not a disconnect (FS-1)', async () => {
  const api = await apiModule();
  const s = new api.LiveSocket('/api/core', { client: hostClient('self'), core: true });
  assert.equal(s.state, 'connecting');
  assert.notEqual(api.connectionDetail().state, 'retry', 'page start: the first attempt is not 已断开');
  FakeSocket.all.at(-1).fail();
  assert.equal(api.connectionDetail().state, 'retry');
  advance(reconnectDelay(1));
  assert.equal(s.state, 'connecting');
  assert.equal(api.connectionDetail().state, 'retry', 'the next attempt after a failure is still reconnecting');
  FakeSocket.all.at(-1).open();
  assert.equal(api.connectionDetail().state, 'ok');
  FakeSocket.all.at(-1).fail();
  advance(reconnectDelay(2));
  assert.equal(api.connectionDetail().state, 'retry', 'connecting again after a lost connection');
  FakeSocket.all.at(-1).open();
  new api.LiveSocket('/api/core?ws=other', { client: hostClient('self'), core: true });
  assert.equal(api.connectionDetail().state, 'ok', 'a workspace switch opening new sockets while another is open stays 已连接');
  // A socket that never opened and stopped after three failures: the manual
  // retry is a reconnect, not a fresh start.
  const dead = new api.LiveSocket('/api/dead', { client: hostClient('self'), core: true });
  for (let i = 0; i < 3; i++) { FakeSocket.all.at(-1).fail(); if (i < 2) advance(reconnectDelay(i + 1)); }
  assert.equal(api.connectionDetail().state, 'stopped');
  assert.equal(dead.retry(), true);
  assert.equal(api.connectionDetail().state, 'retry');
});

test('connectionSummary: 正在连接 until argo proved reachable (BG102-01)', () => {
  const first = { state: 'connecting', recovering: false };
  const rows = [
    [[], { answered: false, opened: false }, 'connecting', 'page start, nothing answered yet'],
    [[first], { answered: false, opened: false }, 'connecting', 'the first socket attempt with no answer yet (slow Argo, new tunnel)'],
    [[first], { answered: false, opened: true }, 'ok', 'a socket opened'],
    [[first], { answered: true, opened: false }, 'ok', 'an HTTP answer: the workspace sockets starting after it do not flash back'],
    [[{ state: 'connecting', recovering: true, failures: 1 }], { answered: false, opened: false }, 'retry', 'a failed attempt is trouble, not 正在连接'],
    [[first], { fetchDown: true, answered: false, opened: false }, 'down', 'a failed request is trouble'],
    // OR-014: a core feed loomd ended no longer delivers its data.
    [[{ state: 'open' }, { state: 'gone', message: 'x' }], { answered: true }, 'stopped', 'an ended core feed'],
    [[{ state: 'unavailable' }], { answered: true }, 'stopped', 'an unavailable core feed'],
  ];
  for (const [sockets, flags, want, why] of rows) assert.equal(connectionSummary(sockets, flags).state, want, why);
});

test('LiveSocket: a fresh page reads 正在连接 until a socket opens or a request is answered (BG102-01)', async () => {
  resetTimers();
  const pageA = await import('../../js/api.js?bg102-socket');
  assert.equal(pageA.connection(), 'connecting', 'before anything answered');
  new pageA.LiveSocket('/api/core', { client: hostClient('self'), core: true });
  assert.equal(pageA.connectionDetail().state, 'connecting');
  FakeSocket.all.at(-1).open();
  assert.equal(pageA.connectionDetail().state, 'ok');
  pageA.closeAllSockets();
  const fetchWas = globalThis.fetch;
  globalThis.fetch = async () => new Response('{}', { status: 200, headers: { 'Content-Type': 'application/json' } });
  try {
    const pageB = await import('../../js/api.js?bg102-fetch');
    await pageB.api.health();
    assert.equal(pageB.connection(), 'ok', 'an answered request with no socket is 已连接');
  } finally { globalThis.fetch = fetchWas; }
});

test('LiveSocket: close code 4005 marks the feature unavailable without retrying or touching the connection state (#2)', async () => {
  const api = await apiModule();
  new api.LiveSocket('/api/core', { client: hostClient('self'), core: true });
  FakeSocket.all[0].open();
  const states = [];
  const s = new api.LiveSocket('/api/feature', { client: hostClient('self'), onState: (state, info) => states.push([state, info?.message]) });
  const before = FakeSocket.all.length;
  const sock = FakeSocket.all[before - 1];
  sock.readyState = FakeSocket.CLOSED; sock.onclose?.({ code: 4005, reason: '文件监听不可用' });
  assert.deepEqual(states.at(-1), ['unavailable', '文件监听不可用']);
  advance(60_000);
  assert.equal(FakeSocket.all.length, before, 'no retry after 4005');
  assert.equal(s.retry(), false);
  assert.equal(api.retryAllSockets(), false);
  assert.equal(api.connectionDetail().state, 'ok');
  assert.equal(api.connectionDetail().failures, 0);
});

test('LiveSocket: stale socket callbacks and close cannot reconnect', async () => {
  const api = await apiModule();
  const s = new api.LiveSocket('/api/stale', { client: hostClient('self') });
  const ws1 = FakeSocket.all[0];
  ws1.fail();
  advance(1000);
  const ws2 = FakeSocket.all[1];
  ws1.fail(); // late duplicate close from the old socket
  assert.equal(FakeSocket.all.length, 2, 'stale callback did not schedule another socket');
  s.close();
  const before = FakeSocket.all.length;
  ws2.fail();
  advance(60_000);
  assert.equal(FakeSocket.all.length, before, 'closed socket did not reconnect');
});

test('LiveSocket: Mac host unknown pauses without spending budget; native live resumes one attempt', async () => {
  const api = await apiModule();
  const { initLink } = await import('../../js/link.js');
  globalThis.window.loomNative = { links: { self: { connection: 'unknown', attempt: 1, max: 3 } } };
  initLink();
  assert.equal(FakeSocket.all.length, 0, 'a new socket waits while the native host is unknown');
  const s = new api.LiveSocket('/api/host', { client: hostClient('self'), core: true, onState: (state) => state });
  assert.equal(s.state, 'waiting-host');
  assert.equal(api.connectionDetail().state, 'waiting');
  assert.equal(api.connectionDetail().failures, 0);
  dispatchNative({ type: 'connection', state: 'live' });
  assert.equal(FakeSocket.all.length, 1, 'native live lets the waiting socket try once');
  assert.equal(api.connectionDetail().failures, 0);
  assert.notEqual(api.connectionDetail().state, 'retry', 'FS-1: the first attempt after the page waited for the host is not 已断开');
  FakeSocket.all[0].fail();
  assert.equal(api.connectionDetail().failures, 1);
  dispatchNative({ type: 'connection', state: 'unknown', attempt: 2, max: 3, message: 'tunnel down' });
  assert.equal(s.state, 'waiting-host');
  assert.equal(api.connectionDetail().failures, 0, 'host outage refunds the paused retry');
  advance(60_000);
  assert.equal(FakeSocket.all.length, 1, 'no page retries while the host is unknown');
  dispatchNative({ type: 'connection', state: 'live' });
  assert.equal(FakeSocket.all.length, 2, 'native recovery resumes one waiting attempt');
  assert.equal(api.connectionDetail().failures, 0);
});

test('LiveSocket: a socket that was open when the Mac lost the host says 正在重连 when it tries again (FS-1)', async () => {
  const api = await apiModule(); // the previous test left the native link live
  const s = new api.LiveSocket('/api/host2', { client: hostClient('self'), core: true });
  FakeSocket.all.at(-1).open();
  dispatchNative({ type: 'connection', state: 'unknown', attempt: 1, max: 3 });
  dispatchNative({ type: 'connection', state: 'live' });
  assert.equal(s.state, 'connecting');
  assert.equal(api.connectionDetail().state, 'retry');
});

test('LiveSocket: an exhausted cycle stops until manual retry', async () => {
  const api = await apiModule();
  const s = new api.LiveSocket('/api/exhausted', { client: hostClient('self'), core: true });
  FakeSocket.all[0].fail();
  advance(1000);
  FakeSocket.all[1].fail();
  advance(2000);
  FakeSocket.all[2].fail();
  assert.equal(s.state, 'exhausted');
  assert.equal(FakeSocket.all.length, 3, 'the third failure starts no fourth attempt');
  assert.equal(api.connectionDetail().state, 'stopped');
  const beforeWake = FakeSocket.all.length;
  dispatchDom('online');
  dispatchDoc('visibilitychange');
  dispatchDom('focus');
  assert.equal(FakeSocket.all.length, beforeWake, 'passive events cannot revive the cycle');
  assert.equal(api.connectionDetail().failures, 3);
  assert.equal(api.retryAllSockets(), true, 'manual retry starts a new cycle');
  assert.equal(api.connectionDetail().failures, 0);
  assert.equal(FakeSocket.all.length, beforeWake + 1);
  assert.equal(s.state, 'connecting');
});

test('LiveSocket: a recovered Mac link gives an exhausted page socket a new round', async () => {
  const api = await apiModule();
  const { initLink } = await import('../../js/link.js');
  // Start from a live link so the socket can exhaust its own budget while the
  // Mac still looks healthy.
  globalThis.window.loomNative = { links: { self: { connection: 'live' } } };
  initLink();
  const s = new api.LiveSocket('/api/exhausted-recovery', { client: hostClient('self'), core: true });
  for (let i = 0; i < 3; i++) {
    FakeSocket.all.at(-1).fail();
    if (i < 2) advance(reconnectDelay(i + 1));
  }
  assert.equal(s.state, 'exhausted');
  const stoppedAt = FakeSocket.all.length;

  dispatchNative({ type: 'connection', state: 'unknown', attempt: 3, max: 3 });
  dispatchNative({ type: 'connection', state: 'live' });
  assert.equal(FakeSocket.all.length, stoppedAt + 1,
    'a live link after an outage starts a fresh page round, no manual click');
  assert.equal(s.state, 'connecting');
  assert.equal(s.cycle.failures, 0, 'the page budget is refilled at the recovery boundary');

  // RTT-only updates are not a transition and must not revive an exhausted cycle.
  FakeSocket.all.at(-1).fail();
  assert.equal(s.cycle.failures, 1);
  dispatchNative({ type: 'rtt', ms: 42 });
  assert.equal(s.cycle.failures, 1, 'an RTT update does not reset the budget');
});

// One window shows every host: only the socket's own host's unknown→live
// transition is its recovery boundary; another host recovering, or another
// host's RTT, changes nothing for it.
test('LiveSocket: another host recovering does not give this host\'s exhausted socket a new round', async () => {
  const api = await apiModule();
  const { initLink } = await import('../../js/link.js');
  globalThis.window.loomNative = { links: { self: { connection: 'live' }, other: { connection: 'live' } } };
  initLink();
  const s = new api.LiveSocket('/api/exhausted-other', { client: hostClient('self'), core: true });
  for (let i = 0; i < 3; i++) {
    FakeSocket.all.at(-1).fail();
    if (i < 2) advance(reconnectDelay(i + 1));
  }
  assert.equal(s.state, 'exhausted');
  const stoppedAt = FakeSocket.all.length;
  dispatchNative({ type: 'connection', hostID: 'other', state: 'unknown', attempt: 3, max: 3 });
  dispatchNative({ type: 'connection', hostID: 'other', state: 'live' });
  dispatchNative({ type: 'rtt', hostID: 'other', ms: 40 });
  assert.equal(FakeSocket.all.length, stoppedAt, 'the other host\'s recovery is not this socket\'s');
  assert.equal(s.state, 'exhausted');
  dispatchNative({ type: 'connection', hostID: 'self', state: 'unknown', attempt: 3, max: 3 });
  dispatchNative({ type: 'connection', hostID: 'self', state: 'live' });
  assert.equal(FakeSocket.all.length, stoppedAt + 1, 'its own host\'s recovery starts a fresh round');
});

test('LiveSocket: retry() detaches a lingering CLOSING socket, dials a fresh one, ignores late onclose, and fires onReconnect', async () => {
  const api = await apiModule();
  let reconnects = 0;
  const s = new api.LiveSocket('/api/closing', {
    client: hostClient('self'),
    core: true,
    onReconnect: () => { reconnects += 1; },
  });
  const ws1 = FakeSocket.all[0];
  ws1.open();
  assert.equal(reconnects, 0);

  // Socket transitions to CLOSING (readyState = 2) before onclose arrives.
  let closedCalls = 0;
  const origClose = ws1.close.bind(ws1);
  ws1.close = () => { closedCalls += 1; origClose(); };
  ws1.readyState = 2; // WebSocket.CLOSING
  assert.equal(s.open, false);
  assert.equal(s.connecting, false);

  assert.equal(s.retry(), true, 'retry accepts a CLOSING socket');
  assert.equal(closedCalls, 1, 'best-effort close called on detached socket');
  assert.equal(FakeSocket.all.length, 2, 'retry dials a fresh WebSocket instead of stalling');
  const ws2 = FakeSocket.all[1];
  assert.equal(s.ws, ws2);
  assert.equal(s.recovering, true);

  // Late onclose from the detached ws1 must be ignored (must not disturb ws2).
  ws1.onclose?.({ code: 1006 });
  assert.equal(s.ws, ws2);
  assert.equal(s.state, 'connecting');

  // Opening ws2 completes recovery and fires onReconnect once.
  ws2.open();
  assert.equal(s.state, 'open');
  assert.equal(reconnects, 1, 'reconnecting from a CLOSING socket fires onReconnect');
});

test('LiveSocket: send() and sendInput() return false when ws.send throws and preserve Uint8Array pass-through', async () => {
  const api = await apiModule();
  const s = new api.LiveSocket('/api/send', { client: hostClient('self') });
  const ws = FakeSocket.all[0];
  ws.open();

  const sent = [];
  ws.send = (payload) => sent.push(payload);
  const bytes = new Uint8Array([1, 2, 3]);
  assert.equal(s.send(bytes), true);
  assert.equal(sent[0], bytes, 'Uint8Array passed through without JSON stringification');
  assert.equal(s.send({ a: 1 }), true);
  assert.equal(sent[1], '{"a":1}');

  // Simulate synchronous DOMException thrown by ws.send on a dropping socket.
  ws.send = () => { throw new Error('InvalidStateError'); };
  assert.equal(s.send('hello'), false);
  assert.equal(s.send({ a: 1 }), false);
  assert.equal(s.sendInput(bytes), false);
  assert.equal(s.sendInput(bytes, false), false);
});

test.after(() => {
  globalThis.window = original.window;
  globalThis.document = original.document;
  globalThis.location = original.location;
  globalThis.WebSocket = original.WebSocket;
  globalThis.setTimeout = original.setTimeout;
  globalThis.clearTimeout = original.clearTimeout;
});

test('terminal list cycle is durable across host waits and stops after the third transport failure', async () => {
  const cycle = new ReconnectCycle();
  let paused = false, releaseHost = null, waits = 0, fetchCalls = 0, failures = 0;
  const offline = () => { failures += 1; const e = new Error('offline'); e.status = 0; return e; };
  const p = loadTerminalList({
    wsId: 'w', cycle,
    fetchList: async () => { fetchCalls += 1; if (failures < 2) throw offline(); return []; },
    isCurrent: () => true,
    hostPaused: () => paused,
    waitForHost: () => { waits += 1; return new Promise((resolve) => { releaseHost = resolve; }); },
    sleep: async () => { if (failures === 2) paused = true; },
  });
  await new Promise((r) => original.setTimeout(r, 10));
  assert.equal(fetchCalls, 2, 'two failures happen before the host pause');
  assert.equal(waits, 1, 'the third attempt waits for native recovery');
  assert.equal(cycle.failureCount, 2, 'host unknown does not spend the backoff');
  paused = false;
  releaseHost();
  const ready = await p;
  assert.equal(ready.state, 'ready');
  assert.equal(ready.attempts, 3);
  assert.equal(cycle.failureCount, 0, 'a success resets the durable cycle');

  // Three consecutive transport failures stop instead of running a fourth.
  const durable = new ReconnectCycle();
  let calls = 0; const sleeps = [];
  const res = await loadTerminalList({
    wsId: 'w', cycle: durable,
    fetchList: async () => { calls += 1; throw Object.assign(new Error('offline'), { status: 0 }); },
    isCurrent: () => true, sleep: async (ms) => { sleeps.push(ms); },
  });
  assert.equal(calls, 3);
  assert.equal(res.state, 'failed');
  assert.equal(res.exhausted, true);
  assert.deepEqual(sleeps, [1000, 2000]);
});

test('terminal list waits before the first request while native host is unknown', async () => {
  const cycle = new ReconnectCycle();
  let paused = true, releaseHost = null, fetches = 0;
  const p = loadTerminalList({
    wsId: 'w', cycle,
    fetchList: async () => { fetches += 1; return []; },
    isCurrent: () => true,
    hostPaused: () => paused,
    waitForHost: () => new Promise((resolve) => { releaseHost = resolve; }),
  });
  await new Promise((r) => original.setTimeout(r, 10));
  assert.equal(fetches, 0);
  assert.equal(cycle.failureCount, 0);
  paused = false;
  releaseHost();
  assert.equal((await p).state, 'ready');
  assert.equal(fetches, 1);
});

import { sseBackoff } from '../../js/reconnect-policy.js';
test('SSE backoff doubles from 1 s and is capped at 60 s', () => {
  assert.deepEqual([1, 2, 3, 4, 7, 8, 20].map(sseBackoff), [1000, 2000, 4000, 8000, 60000, 60000, 60000]);
});

test('a core feed of the window socket (the Agent events, OR-014) drives the status bar like a core socket', async () => {
  const api = await apiModule();
  new api.LiveSocket('/api/events', { client: hostClient('self'), core: true });
  FakeSocket.all[0].open();
  const feed = { core: true, state: 'open', message: '', nextDelay: 0, cycle: new ReconnectCycle() };
  api.coreFeedState(feed);
  assert.equal(api.connectionDetail().state, 'ok');
  Object.assign(feed, { state: 'retry', message: '已断开，1 秒后重连（1/3）', nextDelay: 1000 }); feed.cycle.recordFailure();
  api.coreFeedState(feed);
  assert.equal(api.connectionDetail().state, 'retry');
  assert.equal(api.connectionDetail().delay, 1000);
  Object.assign(feed, { state: 'exhausted', message: '自动重连已停止（3/3）' }); feed.cycle.recordFailure(); feed.cycle.recordFailure();
  api.coreFeedState(feed);
  assert.equal(api.connection(), 'stopped', 'a stopped Agent stream is not 已连接');
  assert.equal(api.connectionDetail().failures, 3);
  Object.assign(feed, { state: 'gone', message: '订阅被拒绝' });
  api.coreFeedState(feed);
  assert.equal(api.connection(), 'stopped', 'a refused core feed is shown too');
  api.coreFeedState(feed, false);
  assert.equal(api.connection(), 'ok', 'a feed that left no longer counts');
});

test('LiveSocket: 1001 terminal closed after open triggers one-shot 150ms fast handoff without spending budget, and terminalIoPath includes epoch only with since', async () => {
  const api = await apiModule();
  assert.equal(api.terminalIoPath('t1'), '/api/terminals/t1/io?flow=1');
  assert.equal(api.terminalIoPath('t1', null, 'ep-1'), '/api/terminals/t1/io?flow=1');
  assert.equal(api.terminalIoPath('t1', 42, 'ep-1'), '/api/terminals/t1/io?flow=1&since=42&epoch=ep-1');

  const s = new api.LiveSocket('/api/terminals/t1/io?flow=1', { client: hostClient('self'), core: true });
  FakeSocket.all.at(-1).open();
  FakeSocket.all.at(-1).fail(1001, 'terminal closed');
  assert.equal(s.cycle.failures, 0, 'handoff 1001 does not spend the 3-attempt failure budget');
  assert.equal(s.nextDelay, 150);
  advance(150);
  assert.equal(FakeSocket.all.length, 2, 'reconnects after 150ms');
  FakeSocket.all.at(-1).open();
  // Immediate second 1001 before STABLE_CONNECTION_MS enters normal backoff (no infinite 150ms loop).
  FakeSocket.all.at(-1).fail(1001, 'terminal closed');
  assert.equal(s.cycle.failures, 1);
  assert.equal(s.nextDelay, 1000);
});

