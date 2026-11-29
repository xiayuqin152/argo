// M1/N8: only a dev machine's own 401 is its pairing problem. A 401 without the
// router's X-Loom-Remote-Host marker is this page's access token, even when the
// request was aimed at a dev machine.
// node --test web/dev/test/host-auth.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';

globalThis.window ??= { addEventListener() {} };
const { bus } = await import('../../js/util.js');
const { authFailed, clearAuthFailed, forgetAuthFailure, reportUnauthorized } = await import('../../js/host-auth.js');

const PAGE = '11111111-1111-4111-8111-111111111111';
const A = '22222222-2222-4222-8222-222222222222';

test('a dev machine\'s marked 401 marks that host; anything else opens the token dialog', () => {
  const events = [];
  const onAuth = (hostID) => events.push(['auth', hostID]);
  const onUnauthorized = () => events.push(['unauthorized']);
  const offAuth = bus.on('hosts-auth', onAuth);
  const offUnauthorized = bus.on('unauthorized', onUnauthorized);
  try {
    reportUnauthorized(A, PAGE, { remoteHeader: A });
    assert.equal(authFailed(A), true);
    assert.deepEqual(events, [['auth', A]], 'the dev machine refused its pairing: no page-level dialog');

    // The local router refusing the page's own token on a request aimed at a
    // dev machine has no marker: the page's credential is the problem (N8).
    clearAuthFailed(A);
    events.length = 0;
    reportUnauthorized(A, PAGE, { remoteHeader: null });
    assert.equal(authFailed(A), false);
    assert.deepEqual(events, [['unauthorized']]);

    events.length = 0;
    reportUnauthorized(PAGE, PAGE, { remoteHeader: null });
    assert.deepEqual(events, [['unauthorized']], 'the page\'s own 401 keeps the dialog');

    // A request that is not refused proves the credential works again.
    reportUnauthorized(A, PAGE, { remoteHeader: A });
    clearAuthFailed(A);
    assert.equal(authFailed(A), false);
    assert.deepEqual(events.at(-1), ['auth', A]);

    // Pairing again / removing the host forgets the verdict silently.
    reportUnauthorized(A, PAGE, { remoteHeader: A });
    const before = events.length;
    forgetAuthFailure(A);
    assert.equal(authFailed(A), false);
    assert.equal(events.length, before);
  } finally {
    offAuth();
    offUnauthorized();
  }
});
