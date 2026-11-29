// N3: before the Mac shell reloads for new server code, the old page caches
// the hashed files whose URL changed, so the reload is a cache-hit start.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { changedAssets, preloadKind, prefetchUpdate } from '../../js/update-prefetch.js';

const page = (imports) => `<!doctype html><head><script type="importmap">${JSON.stringify({ imports })}</script></head>`;
const OLD = { '/js/main.js': '/js/main.js?v=a1', '/js/util.js': '/js/util.js?v=b1', '/css/app.css': '/css/app.css?v=c1' };
const NEW = { '/js/main.js': '/js/main.js?v=a2', '/js/util.js': '/js/util.js?v=b1', '/css/app.css': '/css/app.css?v=c2', '/js/new.js': '/js/new.js?v=d1' };
const index = (html, ok = true) => async (url, init) => {
  assert.equal(init.cache, 'no-store', 'index.html is the new build, not a cached copy');
  if (html instanceof Error) throw html;
  return { ok, text: async () => html };
};

test('only URLs the old page does not have are preloaded', () => {
  assert.deepEqual(changedAssets(OLD, page(NEW)), ['/css/app.css?v=c2', '/js/main.js?v=a2', '/js/new.js?v=d1']);
  assert.deepEqual(changedAssets(OLD, page(OLD)), [], 'same build: nothing');
  for (const html of ['<html></html>', '<script type="importmap">{oops</script>', page({ '/x.js': 'https://evil.example/x.js' }), page({ '/x.js': '//evil.example/x.js' })]) {
    assert.deepEqual(changedAssets(OLD, html), [], html);
  }
});

test('each kind is loaded the way the page uses it, without applying', () => {
  for (const [url, want] of [
    ['/js/main.js?v=1', { tag: 'link', rel: 'modulepreload' }],
    ['/vendor/xterm/xterm.mjs?v=1', { tag: 'link', rel: 'modulepreload' }],
    ['/css/app.css?v=1', { tag: 'link', rel: 'stylesheet', media: 'not all' }],
    ['/vendor/icons/claude.svg?v=1', { tag: 'img' }],
    ['/favicon.svg?v=1', { tag: 'img' }],
    ['/vendor/fonts/x.woff2?v=1', { tag: 'link', rel: 'preload', as: 'font', crossOrigin: 'anonymous' }],
    ['/vendor/x/core.wasm?v=1', { tag: 'link', rel: 'preload', as: 'fetch', crossOrigin: 'anonymous' }],
  ]) assert.deepEqual(preloadKind(url), want, url);
});

test('failures are counted, never thrown; the reload still happens', async () => {
  const seen = [];
  const preload = async (url) => { seen.push(url); if (url.includes('main')) return false; if (url.includes('app.css')) throw new Error('x'); return true; };
  assert.deepEqual(await prefetchUpdate({ fetchImpl: index(page(NEW)), preload, currentImports: OLD, path: '/' }), { fetched: 1, failed: 2 });
  assert.deepEqual(seen.sort(), ['/css/app.css?v=c2', '/js/main.js?v=a2', '/js/new.js?v=d1']);
  const none = async () => { throw new Error('preload must not run'); };
  assert.deepEqual(await prefetchUpdate({ fetchImpl: index(new Error('offline')), preload: none, currentImports: OLD, path: '/' }), { fetched: 0, failed: 1 });
  assert.deepEqual(await prefetchUpdate({ fetchImpl: index('', false), preload: none, currentImports: OLD, path: '/' }), { fetched: 0, failed: 1 });
});

test('at most six preloads run at once', async () => {
  const many = Object.fromEntries(Array.from({ length: 20 }, (_, i) => [`/js/m${i}.js`, `/js/m${i}.js?v=n`]));
  let running = 0, peak = 0;
  const preload = async () => { running++; peak = Math.max(peak, running); await new Promise((r) => setTimeout(r, 2)); running--; return true; };
  assert.deepEqual(await prefetchUpdate({ fetchImpl: index(page(many)), preload, currentImports: {}, path: '/' }), { fetched: 20, failed: 0 });
  assert.ok(peak <= 6 && peak > 1, `peak ${peak}`);
});
