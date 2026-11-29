// Real h() keydown listener -> file explorer callback, with in-memory DOM/API.
// These event traces are offline inputs, not a recording of a native IME.
import test from 'node:test';
import assert from 'node:assert/strict';
import { fixture, initialTree, entry, flush } from './support/file-browser-fixture.mjs';

const hits = f => f.list.querySelectorAll('.files-hit');
const searches = f => f.reads.filter(r => r.kind === 'search');

async function searched(mode = 'name') {
  const f = await fixture();
  await initialTree(f);
  if (mode === 'content') f.root.querySelector('.files-mode').querySelectorAll('button')[1].click();
  f.search.input('中文'); f.tick(200);
  searches(f)[0].resolve({ items: [entry('/fixture/repo-a/中文.md'), entry('/fixture/repo-a/中文-2.md')] });
  await flush(); f.search.focus();
  return f;
}

function keydown(f, key, fields = {}) {
  const event = { key, code: key, keyCode: { Escape: 27, ArrowDown: 40, Enter: 13 }[key], isComposing: false, defaultPrevented: false, ...fields };
  event.preventDefault = () => { event.defaultPrevented = true; };
  f.search.fire('keydown', event);
  return event;
}

for (const key of ['Escape', 'ArrowDown']) test(`raw1: composing ${key} leaves query, focus and native default alone`, async t => {
  const f = await searched(), hit = hits(f)[0], beforeReads = f.reads.length;
  const event = keydown(f, key, { isComposing: true });
  const observed = {
    query: f.search.value,
    prevented: event.defaultPrevented,
    focusInSearch: f.document.activeElement === f.search,
    sameHit: hits(f)[0] === hit,
    extraReads: f.reads.length - beforeReads,
  };
  t.diagnostic(JSON.stringify({ key, keyCode: event.keyCode, isComposing: event.isComposing, observed }));
  assert.deepEqual(observed, { query: '中文', prevented: false, focusInSearch: true, sameHit: true, extraReads: 0 });
});

for (const mode of ['name', 'content']) for (const key of ['Escape', 'ArrowDown']) test(`${mode}: lifecycle and 229 preserve ${key}; the following ordinary key still works`, async () => {
  const f = await searched(mode), hit = hits(f)[0], beforeReads = f.reads.length;
  f.search.fire('compositionstart');
  assert.equal(keydown(f, key).defaultPrevented, false, 'composition state owns an unmarked key');
  assert.equal(f.search.value, '中文');
  assert.equal(f.document.activeElement, f.search);
  assert.equal(hits(f)[0], hit);
  f.search.fire('compositionend');
  assert.equal(keydown(f, key, { keyCode: 229 }).defaultPrevented, false, '229 is owned even with isComposing=false');
  assert.equal(f.search.value, '中文');
  assert.equal(f.document.activeElement, f.search);
  assert.equal(hits(f)[0], hit);
  assert.equal(f.reads.length, beforeReads);
  assert.equal(f.root.querySelector('.files-root').value, '/fixture/repo-a');
  assert.equal(f.root.querySelector('.files-mode').querySelectorAll('button')[mode === 'name' ? 0 : 1].getAttribute('aria-pressed'), 'true');
  // The retained callback must still belong to the original request/scope.
  hit.click();
  assert.deepEqual(f.opened.map(({ hostID, ws, ctx, path }) => ({ hostID, ws, ctx, path })), [
    { hostID: 'host-a', ws: 'ws-a', ctx: 'root:/fixture/repo-a', path: '/fixture/repo-a/中文.md' },
  ]);
  const ordinary = keydown(f, key);
  if (key === 'Escape') {
    assert.equal(f.search.value, '');
    assert.equal(ordinary.defaultPrevented, false);
    assert.equal(f.document.activeElement, f.search);
    assert.equal(hits(f).length, 0);
    assert.ok(f.list.querySelector('[role=treeitem]'), 'ordinary Escape returns to the cached tree');
  } else {
    assert.equal(f.search.value, '中文');
    assert.equal(ordinary.defaultPrevented, true);
    assert.equal(f.document.activeElement, hit, 'ordinary ArrowDown enters the first result');
  }
  await flush();
  assert.equal(f.reads.length, beforeReads, 'no automatic search was introduced');
});

for (const mode of ['name', 'content']) test(`${mode}: IME keys leave the debounce and pending request intact`, async () => {
  const f = await fixture(); await initialTree(f);
  if (mode === 'content') f.root.querySelector('.files-mode').querySelectorAll('button')[1].click();
  f.search.focus(); f.search.input('中文'); f.search.fire('compositionstart');
  for (const key of ['Escape', 'ArrowDown']) assert.equal(keydown(f, key).defaultPrevented, false);
  f.tick(199); assert.equal(searches(f).length, 0);
  f.tick(1); assert.equal(searches(f).length, 1);
  const read = searches(f)[0];
  assert.deepEqual({ hostID: read.hostID, ws: read.ws, path: read.path, q: read.q, mode: read.mode },
    { hostID: 'host-a', ws: 'ws-a', path: '/fixture/repo-a', q: '中文', mode });
  for (const key of ['Escape', 'ArrowDown']) assert.equal(keydown(f, key, { keyCode: 229 }).defaultPrevented, false);
  assert.equal(read.signal.aborted, false);
  assert.equal(f.search.value, '中文'); assert.equal(f.document.activeElement, f.search);
  f.search.fire('compositionend'); f.tick(1000);
  assert.equal(searches(f).length, 1);
  read.resolve({ items: [entry('/fixture/repo-a/中文.md')] }); await flush();
  assert.equal(hits(f).length, 1, 'the original generation still accepts its response');
});

for (const key of ['Escape', 'ArrowDown']) test(`focusout clears stale composition before ordinary ${key}`, async () => {
  const f = await searched(), hit = hits(f)[0];
  f.search.fire('compositionstart'); f.search.fire('focusout'); f.search.focus();
  const event = keydown(f, key);
  if (key === 'Escape') assert.equal(f.search.value, '');
  else { assert.equal(event.defaultPrevented, true); assert.equal(f.document.activeElement, hit); }
});

test('the shared guard handles compositionend before a redispatched Enter without launching a search', async () => {
  const f = await searched(), beforeReads = f.reads.length;
  f.search.fire('compositionstart');
  assert.equal(keydown(f, 'Enter', { keyCode: 229, isComposing: true }).defaultPrevented, false);
  f.search.fire('compositionend');
  assert.equal(keydown(f, 'Enter').defaultPrevented, true);
  f.search.fire('keyup', { key: 'Enter', keyCode: 13 });
  assert.equal(keydown(f, 'Enter').defaultPrevented, false);
  assert.equal(f.search.value, '中文'); assert.equal(f.document.activeElement, f.search);
  f.tick(1000); assert.equal(f.reads.length, beforeReads);
});
