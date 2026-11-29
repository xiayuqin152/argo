// N2: a dev machine's 401 in the terminal list is a pairing problem; the page's
// own daemon's 401 is the access-token case. node --test web/dev/test/workspace-failure-model.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { workspaceListFailure } from '../../js/workspace-failure-model.js';

const PAGE = '11111111-1111-4111-8111-111111111111';
const DEV = '22222222-2222-4222-8222-222222222222';
const failed = (status, remoteHost = null) => ({ state: 'failed', error: Object.assign(new Error('denied'), { status, remoteHost }) });

test('a focused dev machine refuses the credential: pair again, no token words', () => {
  const out = workspaceListFailure(failed(401, DEV), { hostID: DEV, pageHostID: PAGE });
  assert.equal(out.pair, true);
  assert.match(out.message, /这台远程拒绝了 Argo 的凭据/);
  assert.match(out.message, /重新配对/);
  assert.doesNotMatch(out.message, /访问口令/);
});

test('a bare 401 aimed at a dev machine is the page credential, not pairing (R4)', () => {
  const out = workspaceListFailure(failed(401), { hostID: DEV, pageHostID: PAGE });
  assert.equal(out.pair, false);
  assert.match(out.message, /访问口令/);
  assert.doesNotMatch(out.message, /重新配对/);
  const other = workspaceListFailure(failed(401, '99999999-9999-4999-8999-999999999999'), { hostID: DEV, pageHostID: PAGE });
  assert.equal(other.pair, false, 'another host\'s header is not this host\'s refusal');
  assert.match(other.message, /访问口令/);
});

test('the page host 401 keeps the access-token instructions and a retry', () => {
  const out = workspaceListFailure(failed(401), { hostID: PAGE, pageHostID: PAGE });
  assert.equal(out.pair, false);
  assert.match(out.message, /访问口令/);
  assert.match(out.message, /重试/);
});

test('a plain Web page cannot pair, so it says where pairing happens instead', () => {
  const out = workspaceListFailure(failed(401, DEV), { hostID: DEV, pageHostID: PAGE, canPair: false });
  assert.equal(out.pair, false);
  assert.match(out.message, /Mac 版 Argo/);
  assert.doesNotMatch(out.message, /访问口令/);
});

test('other failures keep their own next step and never pair', () => {
  for (const status of [403, 404, 500]) {
    const out = workspaceListFailure(failed(status), { hostID: DEV, pageHostID: PAGE });
    assert.equal(out.pair, false, `HTTP ${status}`);
    assert.ok(out.message.length > 0);
  }
});
