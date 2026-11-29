// H2: a file URL is a host resource. The page loads it through the host's route
// (`/api/hosts/<id>/…`), but a native artifact message names the host with
// `hostID` and must carry the leaf path `/api/image|/api/artifact`: the shell
// checks the path exactly and sends the request to that host's own tunnel.
// node --test web/dev/test/artifact-url.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';

globalThis.window ??= { addEventListener() {} };
const { setHostDirectory } = await import('../../js/host-client.js');
const { fileURL } = await import('../../js/images-model.js');

const A = '22222222-2222-4222-8222-222222222222';

test('a remote file has a routed page URL and a leaf native URL', () => {
  setHostDirectory([{ id: A, name: '远端远程', kind: 'remote', state: 'online', capabilities: [] }]);
  const file = { hostID: A, ws: 'w1', path: '/repo/a.png', terminal: 't1' };
  assert.equal(fileURL(file), `/api/hosts/${A}/image?ws=w1&path=%2Frepo%2Fa.png&terminal=t1`, 'the page loads through the host route');
  assert.equal(fileURL(file, true, { leaf: true }), '/api/image?ws=w1&path=%2Frepo%2Fa.png&terminal=t1', 'the native message carries the leaf path');

  const office = { hostID: A, ws: 'w1', path: '/repo/a.docx' };
  assert.ok(fileURL(office, false, { leaf: true }).startsWith('/api/artifact'), 'office Quick Look uses the artifact leaf');
  assert.throws(() => fileURL({ ws: 'w', path: '/a.png' }), (e) => e.code === 'host_missing', 'a file without a host has no URL');
});
