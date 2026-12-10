// BG10-01: the page key arrives in the ?t= redirect fragment, is kept in this
// origin's storage, leaves the address bar, and rides on changes and sockets.
import test from 'node:test';
import assert from 'node:assert/strict';
import { takePageKey, pageKey, mediaKey, keyHeaders, keyURL, keyPath, mediaURL, ensureEditorKey, ensureMediaKey, retryImageWithMediaKey } from '../../js/page-key.js';

const K = 'ab'.repeat(32), K2 = '12'.repeat(32), E = 'cd'.repeat(32), M = 'ef'.repeat(32), M2 = '34'.repeat(32);
const store = () => { const m = new Map(); return { getItem: (k) => m.get(k) ?? null, setItem: (k, v) => m.set(k, String(v)), removeItem: (k) => m.delete(k), m }; };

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

test('Bug #09: ensureMediaKey, mediaURL, and stale mediaKey clearing on pageKey rotation', async () => {
  const storage = store();
  takePageKey({ hash: '#loom-key=' + K + '&loom-editor=' + E, pathname: '/', search: '' }, storage, null);
  assert.equal(mediaKey(), '');
  assert.equal(mediaURL('/api/image?ws=w1&path=%2Fa.png'), '/api/image?ws=w1&path=%2Fa.png', 'no media key yet');

  const calls = [];
  const answer = (status, body) => async (url, init) => {
    calls.push({ url, method: init.method, key: init.headers['X-Loom-Session'], credentials: init.credentials });
    return { ok: status === 200, status, json: async () => body };
  };
  assert.equal(await ensureMediaKey(answer(401, { error: 'no' }), storage), false, 'refused request not cached');
  assert.equal(await ensureMediaKey(answer(200, { key: 'bad' }), storage), false, 'malformed answer not cached');
  assert.equal(await ensureMediaKey(async () => { throw new Error('offline'); }, storage), false, 'network error not cached');

  // Concurrent calls share one in-flight request.
  let resolveSlow;
  const slowFetch = (url, init) => {
    calls.push({ url, method: init.method, key: init.headers['X-Loom-Session'], credentials: init.credentials });
    return new Promise((r) => { resolveSlow = () => r({ ok: true, status: 200, json: async () => ({ key: M }) }); });
  };
  const p1 = ensureMediaKey(slowFetch, storage);
  const p2 = ensureMediaKey(slowFetch, storage);
  const before = calls.length;
  resolveSlow();
  assert.deepEqual(await Promise.all([p1, p2]), [true, true]);
  assert.equal(calls.length, before, 'concurrent calls deduped');
  assert.deepEqual(calls.at(-1), { url: '/api/auth/media-key', method: 'POST', key: K, credentials: 'same-origin' });
  assert.equal(mediaKey(), M);
  assert.equal(storage.m.get('loom.mediaKey'), M);
  assert.equal(storage.m.get('loom.mediaKeyOwner'), K);

  // Cached: no second request.
  assert.equal(await ensureMediaKey(() => assert.fail('must use cached media key'), storage), true);

  // mediaURL appends ?mk= only to /api/ URLs, handles query/fragment, and is idempotent.
  assert.equal(mediaURL('/api/files/mermaid.js'), '/api/files/mermaid.js?mk=' + M);
  assert.equal(mediaURL('/api/image?ws=w1&path=%2Fa.png'), '/api/image?ws=w1&path=%2Fa.png&mk=' + M);
  assert.equal(mediaURL('/api/artifact?ws=w1&path=%2Fa.pdf#page=2'), '/api/artifact?ws=w1&path=%2Fa.pdf&mk=' + M + '#page=2');
  assert.equal(mediaURL('/api/files/mermaid.js#top'), '/api/files/mermaid.js?mk=' + M + '#top');
  assert.equal(mediaURL('/api/image?ws=w1&mk=' + M), '/api/image?ws=w1&mk=' + M, 'idempotent');
  assert.equal(mediaURL(mediaURL('/api/image?ws=w1')), '/api/image?ws=w1&mk=' + M, 'double-wrap idempotent');
  assert.equal(mediaURL('blob:http://127.0.0.1/abc'), 'blob:http://127.0.0.1/abc');
  assert.equal(mediaURL('data:image/png;base64,AA=='), 'data:image/png;base64,AA==');
  assert.equal(mediaURL('https://example.com/a.png'), 'https://example.com/a.png');
  assert.equal(mediaURL('/vendor/icons/claude.svg'), '/vendor/icons/claude.svg');

  // Reload with same pageKey restores mediaKey from storage.
  takePageKey({ hash: '', pathname: '/', search: '' }, storage, null);
  assert.equal(mediaKey(), M);

  // Fresh #loom-key= with rotated key clears mediaKey and removes stale storage entries.
  takePageKey({ hash: '#loom-key=' + K2 + '&loom-editor=' + E, pathname: '/', search: '' }, storage, null);
  assert.equal(mediaKey(), '');
  assert.equal(storage.m.has('loom.mediaKey'), false);
  assert.equal(storage.m.has('loom.mediaKeyOwner'), false);

  // Owner mismatch in storage (e.g., pageKey replaced externally) discards stale mediaKey.
  storage.setItem('loom.pageKey', K2);
  storage.setItem('loom.mediaKey', M);
  storage.setItem('loom.mediaKeyOwner', K);
  takePageKey({ hash: '', pathname: '/', search: '' }, storage, null);
  assert.equal(mediaKey(), '', 'mismatched mediaKeyOwner discarded');
  assert.equal(await ensureMediaKey(answer(200, { key: M2 }), storage), true);
  assert.equal(mediaKey(), M2);

  // No pageKey -> ensureMediaKey resolves false without network call.
  takePageKey({ hash: '', pathname: '/', search: '' }, store(), null);
  assert.equal(mediaKey(), '');
  assert.equal(await ensureMediaKey(() => assert.fail('must not fetch without pageKey'), store()), false);
});

test('F03/F05: strict mediaKeyOwner, same-session #loom-key restore, atomic quota failures, askingMedia clobber race, and retryImageWithMediaKey', async (t) => {
  // 1. Unowned loom.mediaKey (missing loom.mediaKeyOwner) is strictly rejected.
  const storage = store();
  storage.setItem('loom.pageKey', K);
  storage.setItem('loom.mediaKey', M);
  takePageKey({ hash: '', pathname: '/', search: '' }, storage, null);
  assert.equal(mediaKey(), '', 'F05: unowned loom.mediaKey without loom.mediaKeyOwner must be discarded');

  // 2. Reload via #loom-key=<same key> restores valid cached mediaKey when prevOwner === key.
  storage.setItem('loom.mediaKeyOwner', K);
  takePageKey({ hash: '#loom-key=' + K + '&loom-editor=' + E, pathname: '/', search: '' }, storage, null);
  assert.equal(mediaKey(), M, 'F03: same-session #loom-key reload preserves matching cached mediaKey');
  assert.equal(storage.m.get('loom.mediaKey'), M);
  assert.equal(storage.m.get('loom.mediaKeyOwner'), K);

  // 3. Quota failure when writing STORE on rotated key still cleared stale mediaKey/owner beforehand.
  const quotaStore = {
    m: new Map([['loom.pageKey', K], ['loom.mediaKey', M], ['loom.mediaKeyOwner', K]]),
    getItem(k) { return this.m.get(k) ?? null; },
    removeItem(k) { this.m.delete(k); },
    setItem(k, v) {
      if (k === 'loom.pageKey') throw new Error('QuotaExceededError');
      this.m.set(k, String(v));
    },
  };
  takePageKey({ hash: '#loom-key=' + K2 + '&loom-editor=' + E, pathname: '/', search: '' }, quotaStore, null);
  assert.equal(mediaKey(), '');
  assert.equal(quotaStore.m.has('loom.mediaKey'), false, 'F05: stale mediaKey cleared before STORE write');
  assert.equal(quotaStore.m.has('loom.mediaKeyOwner'), false, 'F05: stale mediaKeyOwner cleared before STORE write');

  // 4. Quota failure writing MEDIA_OWNER_STORE inside askMediaKey clears previous owner first so stale owner never lingers.
  const ownerQuotaStore = {
    m: new Map([['loom.pageKey', K], ['loom.mediaKey', M], ['loom.mediaKeyOwner', K]]),
    getItem(k) { return this.m.get(k) ?? null; },
    removeItem(k) { this.m.delete(k); },
    setItem(k, v) {
      if (k === 'loom.mediaKeyOwner') throw new Error('QuotaExceededError');
      this.m.set(k, String(v));
    },
  };
  takePageKey({ hash: '#loom-key=' + K2, pathname: '/', search: '' }, ownerQuotaStore, null);
  // Simulate stale owner left in storage before askMediaKey runs.
  ownerQuotaStore.m.set('loom.mediaKeyOwner', K2);
  const okPartial = await ensureMediaKey(async () => ({ ok: true, status: 200, json: async () => ({ key: M2 }) }), ownerQuotaStore);
  assert.equal(okPartial, true);
  assert.equal(ownerQuotaStore.m.has('loom.mediaKeyOwner'), false, 'F05: previous owner cleared before writing MEDIA_STORE/MEDIA_OWNER_STORE');

  // 5. askingMedia clobber race: old in-flight request finishing after key rotation must not clear new askingMedia.
  const raceStorage = store();
  takePageKey({ hash: '#loom-key=' + K, pathname: '/', search: '' }, raceStorage, null);
  let resolveOld, resolveNew;
  let newFetches = 0;
  const oldFetch = () => new Promise((r) => { resolveOld = () => r({ ok: true, status: 200, json: async () => ({ key: M }) }); });
  const newFetch = () => {
    newFetches++;
    return new Promise((r) => { resolveNew = () => r({ ok: true, status: 200, json: async () => ({ key: M2 }) }); });
  };
  const pOld = ensureMediaKey(oldFetch, raceStorage);
  takePageKey({ hash: '#loom-key=' + K2, pathname: '/', search: '' }, raceStorage, null);
  const pNew1 = ensureMediaKey(newFetch, raceStorage);
  resolveOld();
  assert.equal(await pOld, false, 'stale key response rejected after key rotation');
  assert.equal(mediaKey(), '', 'stale key response must not populate mediaKey');
  const pNew2 = ensureMediaKey(newFetch, raceStorage);
  assert.equal(pNew2, pNew1, 'F05: old request finally() must not clear active askingMedia for newer key');
  assert.equal(newFetches, 1, 'single-flight deduplication preserved across key rotation');
  resolveNew();
  assert.deepEqual(await Promise.all([pNew1, pNew2]), [true, true]);
  assert.equal(mediaKey(), M2);

  // 6. retryImageWithMediaKey: retries once with ?mk= when initial load erred without ?mk=, and fails permanently if retry fails or ?mk= already present.
  const retryStorage = store();
  takePageKey({ hash: '#loom-key=' + K, pathname: '/', search: '' }, retryStorage, null);
  assert.equal(mediaKey(), '');
  t.mock.method(globalThis, 'fetch', async () => ({ ok: true, status: 200, json: async () => ({ key: M }) }));
  const makeImg = (src) => {
    const listeners = new Set();
    return {
      src,
      getAttribute(name) { return name === 'src' ? this.src : null; },
      addEventListener(type, fn) { if (type === 'error') listeners.add(fn); },
      removeEventListener(type, fn) { if (type === 'error') listeners.delete(fn); },
      emitError() { for (const fn of [...listeners]) fn(); },
    };
  };
  const rawUrl = '/api/image?ws=w1&path=%2Fa.png';
  const img = makeImg(rawUrl);
  let fails = 0;
  retryImageWithMediaKey(img, rawUrl, () => { fails++; });
  img.emitError();
  await new Promise((r) => setTimeout(r, 0));
  assert.equal(fails, 0, 'first error without ?mk= fetches mediaKey and retries instead of permanently failing');
  assert.equal(img.src, `${rawUrl}&mk=${M}`, 'retried img.src appends ?mk=');
  // Second error after ?mk= is present invokes onFail once.
  img.emitError();
  img.emitError();
  assert.equal(fails, 1, 'second error after retry invokes onFail exactly once');

  // Image already carrying ?mk= fails immediately without retry.
  const imgWithMk = makeImg(`${rawUrl}&mk=${M}`);
  let failsWithMk = 0;
  retryImageWithMediaKey(imgWithMk, rawUrl, () => { failsWithMk++; });
  imgWithMk.emitError();
  assert.equal(failsWithMk, 1);

  // Clean up module state.
  takePageKey({ hash: '', pathname: '/', search: '' }, store(), null);
});
