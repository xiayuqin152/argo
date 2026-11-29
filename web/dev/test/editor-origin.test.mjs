// The dev-machine editor is a different origin from this page. These tests pin
// the origin the page is allowed to load per host, the cookie acknowledgement
// handshake with the Mac shell, and the window-message guard.
// node --test web/dev/test/editor-origin.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  EDITOR_COOKIE_EVENT, EditorSessions, editorCookieAck, editorFrameURL, editorOrigin,
} from '../../js/editor-origin.js';

const H1 = '11111111-1111-4111-8111-111111111111';
const H2 = '22222222-2222-4222-8222-222222222222';
const O1 = 'http://127.0.0.1:52001';
const O2 = 'http://127.0.0.1:52002';
const at = (ms) => new Date(Date.now() + ms).toISOString();

test('only a canonical literal loopback origin is accepted', () => {
  assert.equal(editorOrigin(O1), O1);
  assert.equal(editorOrigin('http://127.0.0.1:1'), 'http://127.0.0.1:1');
  assert.equal(editorOrigin('http://127.0.0.1:65535'), 'http://127.0.0.1:65535');
  for (const bad of ['http://127.0.0.1:0', 'http://127.0.0.1:65536', 'http://localhost:52001', 'https://127.0.0.1:52001',
    'http://127.0.0.1:52001/', 'http://127.0.0.1:52001/vscode/', 'http://user@127.0.0.1:52001', 'http://127.0.0.1',
    'http://127.0.0.1:052001', 'HTTP://127.0.0.1:52001', '', null, 52001]) {
    assert.equal(editorOrigin(bad), null, String(bad));
  }
});

test('a host\'s editor frame is only that host\'s /vscode/ path on its own origin', () => {
  assert.equal(editorFrameURL(O1, '/vscode/?workspace=%2Fprivate%2Fa.code-workspace'), `${O1}/vscode/?workspace=%2Fprivate%2Fa.code-workspace`);
  assert.equal(editorFrameURL(O2, '/vscode/'), `${O2}/vscode/`);
  for (const bad of ['http://evil.example/vscode/', '//evil.example/vscode/', '/api/projects', '/vscode/../api/projects',
    '/vscode/%5c..%5capi', 'vscode/', '/VSCode/', '/vscode', '/vscode/\r\nX: y', '']) {
    assert.equal(editorFrameURL(O1, bad), null, bad);
  }
  assert.equal(editorFrameURL('http://localhost:52001', '/vscode/'), null, 'a non-canonical origin is never the base');
});

test('the shell acknowledgement must name this host, this origin and this rotation', () => {
  const expiresAt = at(300_000);
  assert.deepEqual(editorCookieAck({ type: EDITOR_COOKIE_EVENT, hostID: H1, origin: O1, expiresAt }), { hostID: H1, origin: O1, expiresAt: Date.parse(expiresAt), ok: true });
  assert.equal(editorCookieAck({ type: 'hosts', hostID: H1, origin: O1, expiresAt }), null);
  assert.equal(editorCookieAck({ type: EDITOR_COOKIE_EVENT, hostID: H1, origin: 'http://localhost:52001', expiresAt }), null);
  assert.equal(editorCookieAck({ type: EDITOR_COOKIE_EVENT, hostID: H1, origin: O1, expiresAt: 'not a date' }), null);
  assert.deepEqual(editorCookieAck({ type: EDITOR_COOKIE_EVENT, hostID: H1, ok: false, message: '装不进去' }), { hostID: H1, ok: false, message: '装不进去' });
  assert.deepEqual(editorCookieAck({ type: EDITOR_COOKIE_EVENT, hostID: H2, origin: O1, expiresAt }, { hostID: H1 }), null);
  assert.deepEqual(editorCookieAck({ type: EDITOR_COOKIE_EVENT, hostID: H1, origin: O2, expiresAt }, { hostID: H1, origin: O1 }), null);
});

function harness({ timeout = 1_000, now = () => Date.now() } = {}) {
  const requests = [], timers = [], waiters = [];
  const info = new Map([[H1, { origin: O1, expiresAt: at(300_000) }], [H2, { origin: O2, expiresAt: at(300_000) }]]);
  const sessions = new EditorSessions({
    now,
    timeout,
    request: async (hostID, force) => { requests.push({ hostID, force }); return info.get(hostID); },
    setTimer: (fn, ms) => { const t = { fn, ms }; timers.push(t); return t; },
    clearTimer: (t) => { if (t) t.cleared = true; },
  });
  return { sessions, requests, timers, info, H1, H2 };
}

test('each host gets its own editor origin, and the session waits for the shell ack', async () => {
  const { sessions, requests } = harness();
  const first = sessions.ensure(H1);
  const second = sessions.ensure(H2);
  await Promise.resolve();
  assert.deepEqual(requests, [{ hostID: H1, force: false }, { hostID: H2, force: false }], 'one request per host');
  assert.equal(sessions.ack({ type: EDITOR_COOKIE_EVENT, hostID: H2, origin: O2, expiresAt: at(300_000) }), true);
  assert.equal((await second).origin, O2);
  assert.equal(sessions.peek(H1), null, 'host 1 is still waiting for its own ack');
  assert.equal(sessions.ack({ type: EDITOR_COOKIE_EVENT, hostID: H1, origin: O1, expiresAt: at(300_000) }), true);
  assert.deepEqual((await first).origin, O1);
});

test('an ack for another host or another origin cannot settle a wait', async () => {
  const { sessions } = harness();
  const waiting = sessions.ensure(H1);
  await Promise.resolve();
  assert.equal(sessions.ack({ type: EDITOR_COOKIE_EVENT, hostID: H2, origin: O2, expiresAt: at(300_000) }), false);
  assert.equal(sessions.ack({ type: EDITOR_COOKIE_EVENT, hostID: H1, origin: O2, expiresAt: at(300_000) }), false);
  assert.equal(sessions.ack({ type: EDITOR_COOKIE_EVENT, hostID: H1, origin: 'http://localhost:52001', expiresAt: at(300_000) }), false);
  assert.equal(sessions.peek(H1), null);
  assert.equal(sessions.ack({ type: EDITOR_COOKIE_EVENT, hostID: H1, origin: O1, expiresAt: at(300_000) }), true);
  assert.equal((await waiting).origin, O1);
});

test('a stale rotation ack does not replace a newer session', async () => {
  const { sessions, info } = harness();
  const first = sessions.ensure(H1);
  await Promise.resolve();
  const t1 = at(300_000);
  sessions.ack({ type: EDITOR_COOKIE_EVENT, hostID: H1, origin: O1, expiresAt: t1 });
  await first;
  // The router now issues a later deadline for the renewal.
  const t2 = at(600_000);
  info.set(H1, { origin: O1, expiresAt: t2 });
  const renewal = sessions.ensure(H1, { force: true });
  await Promise.resolve();
  assert.equal(sessions.ack({ type: EDITOR_COOKIE_EVENT, hostID: H1, origin: O1, expiresAt: at(100_000) }), false, 'an older expiry cannot settle the renewal');
  assert.equal(sessions.ack({ type: EDITOR_COOKIE_EVENT, hostID: H1, origin: O1, expiresAt: new Date(Date.parse(t2) - 900).toISOString() }), true,
    'a shell that serializes the same deadline with less precision still settles it');
  assert.equal((await renewal).expiresAt, Date.parse(t2));
});

test('concurrent frames of one host share one request', async () => {
  const { sessions, requests } = harness();
  const a = sessions.ensure(H1), b = sessions.ensure(H1);
  await Promise.resolve();
  assert.equal(requests.length, 1);
  sessions.ack({ type: EDITOR_COOKIE_EVENT, hostID: H1, origin: O1, expiresAt: at(300_000) });
  assert.equal(await a, await b);
});

test('an expired session is renewed, a valid one is reused', async () => {
  let now = Date.now();
  const { sessions, requests, info } = harness({ now: () => now });
  const first = sessions.ensure(H1);
  await Promise.resolve();
  sessions.ack({ type: EDITOR_COOKIE_EVENT, hostID: H1, origin: O1, expiresAt: at(300_000) });
  await first;
  assert.equal((await sessions.ensure(H1)).origin, O1);
  assert.equal(requests.length, 1, 'inside the validity period the credential is reused');
  now += 400_000;
  const next = at(900_000);
  info.set(H1, { origin: O1, expiresAt: next });
  const renewed = sessions.ensure(H1);
  await Promise.resolve();
  assert.deepEqual(requests[1], { hostID: H1, force: true }, 'past the renewal margin the page asks for a rotation');
  sessions.ack({ type: EDITOR_COOKIE_EVENT, hostID: H1, origin: O1, expiresAt: next });
  assert.equal((await renewed).expiresAt, Date.parse(next));
});

test('an editor origin equal to the page origin is refused', async () => {
  const sessions = new EditorSessions({ pageOrigin: O1, request: async () => ({ origin: O1, expiresAt: at(300_000) }) });
  await assert.rejects(sessions.ensure(H1), /编辑器来源无效/);
});

test('an acknowledgement that arrives before the HTTP response is not lost', async () => {
  const expiresAt = at(300_000);
  let sessions;
  sessions = new EditorSessions({
    request: async () => {
      // The native connection often answers first: the router sends the
      // editor event before it writes the browser response.
      sessions.ack({ type: EDITOR_COOKIE_EVENT, hostID: H1, origin: O1, expiresAt });
      return { origin: O1, expiresAt };
    },
  });
  const session = await sessions.ensure(H1);
  assert.equal(session.origin, O1);
  assert.equal(session.expiresAt, Date.parse(expiresAt));
});

test('an acknowledgement stored before the request also settles the next wait', async () => {
  const expiresAt = at(300_000);
  let sessions;
  sessions = new EditorSessions({ request: async () => ({ origin: O1, expiresAt }) });
  sessions.ack({ type: EDITOR_COOKIE_EVENT, hostID: H1, origin: O1, expiresAt });
  assert.equal((await sessions.ensure(H1)).origin, O1);
});

test('a failure ack that arrived during the request rejects it instead of timing out', async () => {
  let sessions;
  sessions = new EditorSessions({
    request: async () => {
      sessions.ack({ type: EDITOR_COOKIE_EVENT, hostID: H1, ok: false, message: '装不进 Cookie 存储' });
      return { origin: O1, expiresAt: at(300_000) };
    },
  });
  await assert.rejects(sessions.ensure(H1), /装不进 Cookie 存储/);
});

test('a shell failure or a host going offline fails the waiting frame', async () => {
  const failed = harness().sessions;
  const a = failed.ensure(H1);
  await Promise.resolve();
  failed.ack({ type: EDITOR_COOKIE_EVENT, hostID: H1, ok: false, message: '钥匙串拒绝' });
  await assert.rejects(a, /钥匙串拒绝/);

  const gone = harness().sessions;
  const b = gone.ensure(H2);
  await Promise.resolve();
  gone.forget(H2);
  await assert.rejects(b, /已离线/);
  assert.equal(gone.peek(H2), null);
});

test('an ack timeout fails instead of starting an iframe without a cookie', async () => {
  const { sessions, timers } = harness({ timeout: 1234 });
  const waiting = sessions.ensure(H1);
  await Promise.resolve();
  const timer = timers.find((t) => t.ms === 1234);
  assert.ok(timer, 'the wait is bounded');
  timer.fn();
  await assert.rejects(waiting, /超时/);
});
