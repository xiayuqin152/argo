// BG10-01: the page key arrives in the ?t= redirect fragment, is kept in this
// origin's storage, leaves the address bar, and rides on changes and sockets.
import test from 'node:test';
import assert from 'node:assert/strict';
import { takePageKey, pageKey, keyHeaders, keyURL, keyPath, ensureEditorKey } from '../../js/page-key.js';

const K = 'ab'.repeat(32), E = 'cd'.repeat(32);
const store = () => { const m = new Map(); return { getItem: (k) => m.get(k) ?? null, setItem: (k, v) => m.set(k, String(v)), m }; };

test('the fragment key is stored and removed from the address bar', () => {
  const storage = store();
  const replaced = [];
  const history = { state: { s: 1 }, replaceState: (state, _t, url) => replaced.push([state, url]) };
  assert.equal(takePageKey({ hash: '#loom-key=' + K + '&loom-editor=' + E, pathname: '/', search: '?ws=a' }, storage, history), K);
  assert.equal(storage.m.get('loom.pageKey'), K);
  assert.equal(storage.m.get('loom.editorKey'), E);
  assert.deepEqual(replaced, [[{ s: 1 }, '/?ws=a']]);
  assert.equal(pageKey(), K);
  // A reload (no fragment) reads both back.
  assert.equal(takePageKey({ hash: '', pathname: '/', search: '' }, storage, history), K);
  assert.equal(keyPath('/vscode/'), '/vscode/~' + E + '/');
  assert.equal(replaced.length, 1);
});

test('requests carry the key; nothing is added without one', () => {
  takePageKey({ hash: '#loom-key=' + K + '&loom-editor=' + E, pathname: '/', search: '' }, store(), null);
  assert.deepEqual(keyHeaders({ 'Content-Type': 'application/json' }), { 'Content-Type': 'application/json', 'X-Loom-Session': K });
  assert.deepEqual(keyHeaders(undefined), { 'X-Loom-Session': K });
  assert.equal(keyURL('ws://h/api/x?ws=a'), 'ws://h/api/x?ws=a&pk=' + K);
  assert.equal(keyURL('ws://h/api/x'), 'ws://h/api/x?pk=' + K);
  assert.equal(keyPath('/vscode/?folder=%2Fa'), '/vscode/~' + E + '/?folder=%2Fa', 'the editor key, never the page key');
  assert.equal(keyPath('/api/x'), '/api/x');
  takePageKey({ hash: '#other', pathname: '/', search: '' }, store(), null);
  assert.equal(pageKey(), '');
  assert.equal(keyHeaders(undefined), undefined);
  assert.equal(keyURL('ws://h/api/x'), 'ws://h/api/x');
  assert.equal(keyPath('/vscode/?folder=%2Fa'), '/vscode/?folder=%2Fa');
});

// BG69-02: a page restored with only its page key asks for the editor key
// (POST with the page key, like any change); without one it says so.
test('a page without its editor key asks argo for it, and only with the page key', async () => {
  const storage = store();
  storage.setItem('loom.pageKey', K); // saved before editor keys
  takePageKey({ hash: '', pathname: '/', search: '' }, storage, null);
  assert.equal(keyPath('/vscode/'), '/vscode/', 'no editor key yet');
  const calls = [];
  const answer = (status, body) => async (url, init) => {
    calls.push({ url, method: init.method, key: init.headers['X-Loom-Session'], credentials: init.credentials });
    return { ok: status === 200, status, json: async () => body };
  };
  assert.equal(await ensureEditorKey(answer(401, { error: 'x' }), storage), false, 'a refused request');
  assert.equal(await ensureEditorKey(answer(200, { key: 'not-hex' }), storage), false, 'a malformed answer');
  assert.equal(await ensureEditorKey(async () => { throw new Error('offline'); }, storage), false, 'no connection');
  assert.equal(await ensureEditorKey(answer(200, { key: E }), storage), true, 'a failure is not remembered');
  assert.deepEqual(calls[0], { url: '/api/auth/editor-key', method: 'POST', key: K, credentials: 'same-origin' });
  assert.equal(keyPath('/vscode/'), '/vscode/~' + E + '/');
  assert.equal(storage.m.get('loom.editorKey'), E);
  const n = calls.length;
  assert.equal(await ensureEditorKey(answer(500, {}), storage), true, 'kept: no second request');
  assert.equal(calls.length, n);
  // No page key at all: nothing to ask with.
  takePageKey({ hash: '', pathname: '/', search: '' }, store(), null);
  assert.equal(await ensureEditorKey(() => assert.fail('asked without a page key'), store()), false);
});
