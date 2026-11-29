// node --test web/dev/test/ - N4: when a visited workspace may be drawn from
// its pool panes before the terminal list read answers.
import test from 'node:test';
import assert from 'node:assert/strict';
import { holdList, revisitList, terminalLeaves } from '../../js/revisit-model.js';

const t = (id) => ({ id, ws: 'w1', alive: true });
const tab = (id, tree) => ({ id, tree, focus: 'terminal:' + (tree.id || tree.a?.id) });
const split = (a, b) => ({ d: 'h', r: 0.5, a: { k: 'terminal', id: a }, b: { k: 'terminal', id: b } });
const all = () => true;

test('split trees name every terminal leaf, old {t} leaves included', () => {
  assert.deepEqual(terminalLeaves(split('a', 'b')), ['a', 'b']);
  assert.deepEqual(terminalLeaves({ t: 'old' }), ['old']);
  assert.deepEqual(terminalLeaves({ d: 'v', r: 0.5, a: { k: 'browser', id: 'x' }, b: { k: 'terminal', id: 'c' } }), ['c']);
  assert.deepEqual(terminalLeaves(null), []);
});

test('a visited workspace whose saved layout is fully present is drawn at once', () => {
  const contexts = { 'root:/a': { tabs: [tab('t1', split('a', 'b')), tab('t2', { k: 'terminal', id: 'c' })], active: 't1' } };
  const list = revisitList({ cached: [t('a'), t('b'), t('c')], contexts, present: all });
  assert.deepEqual(list.map((x) => x.id), ['a', 'b', 'c']);
});

test('first visit or a failed last read keeps the loading state', () => {
  assert.equal(revisitList({ cached: undefined, contexts: {}, present: all }), null);
  assert.equal(revisitList({ cached: null, contexts: {}, present: all }), null);
});

test('no pane present at all keeps the loading state', () => {
  assert.equal(revisitList({ cached: [], contexts: {}, present: all }), null);
  assert.equal(revisitList({ cached: [t('a')], contexts: {}, present: () => false }), null);
});

test('a layout terminal whose pane left the pool keeps the loading state', () => {
  // The pool no longer holds the pane at all (closed elsewhere, host retired):
  // the first frame would miss a split, so the authoritative list decides.
  const contexts = { 'root:/a': { tabs: [tab('t1', split('a', 'b'))], active: 't1' } };
  assert.equal(revisitList({ cached: [t('a'), t('b')], contexts, present: (id) => id !== 'b' }), null);
  assert.equal(revisitList({ cached: [t('a')], contexts, present: all }), null);
});

test('a released-but-retained pool pane still draws at once and revives on demand', () => {
  // LRU released b's xterm/socket, but the pane stays in the pool with its
  // slot. The first frame is drawn (b revives via ensureOpen); only a pane
  // gone from the pool entirely forces the loading state.
  const contexts = { 'root:/a': { tabs: [tab('t1', split('a', 'b'))], active: 't1' } };
  const released = new Set(['b']); // present in pool, released flag set
  const list = revisitList({ cached: [t('a'), t('b')], contexts, present: (id) => id === 'a' || released.has(id) });
  assert.deepEqual(list.map((x) => x.id), ['a', 'b']);
});

test('a cached terminal without a present pane and outside the layout is just left out', () => {
  const contexts = { 'root:/a': { tabs: [tab('t1', { k: 'terminal', id: 'a' })], active: 't1' } };
  const list = revisitList({ cached: [t('a'), t('gone')], contexts, present: (id) => id === 'a' });
  assert.deepEqual(list.map((x) => x.id), ['a']);
});

test('FT63-01: a re-read of the confirmed workspace on screen keeps it drawn only when every pane is live', () => {
  const terms = [t('a'), t('b')];
  for (const [name, args, want] of [
    ['confirmed, all live', { ready: true, terms, live: all }, ['a', 'b']],
    ['never confirmed or last read failed', { ready: false, terms, live: all }, null],
    ['no terminal to keep', { ready: true, terms: [], live: all }, null],
    ['a pane released', { ready: true, terms, live: (id) => id !== 'b' }, null],
  ]) assert.deepEqual(holdList(args)?.map((x) => x.id) ?? null, want, name);
});
