import test from 'node:test';
import assert from 'node:assert/strict';
import { api, qs } from '../../js/api.js';

test('root-scoped API requests preserve complete paths as repeated query values', async t => {
  const roots = ['/selected/a,b', '/selected/end ', '/selected/a', '/selected/b'];
  const requests = [];
  t.mock.method(globalThis, 'fetch', async path => {
    requests.push(new URL(path, 'http://fixture.invalid'));
    return { ok: true, text: async () => '{}' };
  });
  await api.gitStatus('workspace', roots);
  await api.indexStatus('workspace', roots);
  await api.vscodeUrl('workspace', 'root:' + roots[0], roots, 'iframe');
  assert.deepEqual(requests.map(r => r.pathname), ['/api/git/status', '/api/index/status', '/api/vscode/url']);
  for (const request of requests) assert.deepEqual(request.searchParams.getAll('roots'), roots);
  assert.deepEqual(new URLSearchParams(qs({ ws: 'workspace', roots })).getAll('roots'), roots, 'watch uses the same query transport');
  assert.equal(new URLSearchParams(qs({ roots: [] })).has('roots'), false, 'omitted roots select the workspace scope');
  assert.deepEqual(new URLSearchParams(qs({ roots: [''] })).getAll('roots'), [''], 'an invalid explicit empty item reaches the server validation intact');
});

test('snapshot uploads send the browser multipart body without overriding its boundary', async t => {
  const form = new FormData();
  form.append('file', new Blob(['exact\nunsaved\n']), '中文 file.js');
  t.mock.method(globalThis, 'fetch', async (path, options) => {
    assert.equal(path, '/api/upload');
    assert.equal(options.method, 'POST');
    assert.equal(options.body, form);
    assert.equal(options.headers, undefined);
    assert.equal(await options.body.get('file').text(), 'exact\nunsaved\n');
    return { ok: true, text: async () => '[{"path":"/private/中文 file.js"}]' };
  });
  assert.deepEqual(await api.upload(form), [{ path: '/private/中文 file.js' }]);
});
