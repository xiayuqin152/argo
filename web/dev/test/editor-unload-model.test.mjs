import test from 'node:test';
import assert from 'node:assert/strict';
import { planUnload, nextUnloadAt, releaseOrder, EDITOR_UNLOAD } from '../../js/editor-unload-model.js';

const MIN = 60 * 1000;
const f = (key, o = {}) => ({ key, live: true, shown: false, review: false, hiddenAt: 0, lastShown: 0, ...o });
const clean = async () => false;

test('default policy disables timed idle eviction and keeps up to 16 hidden clean frames', async () => {
  assert.equal(EDITOR_UNLOAD.idleMs, Infinity);
  assert.equal(EDITOR_UNLOAD.maxHidden, 16);
  const frames = [f('shown', { shown: true }), ...Array.from({ length: 16 }, (_, i) => f(`h${i}`, { hiddenAt: 0, lastShown: i + 1 }))];
  assert.deepEqual(await planUnload(frames, 24 * 60 * MIN, EDITOR_UNLOAD, clean), [], '16 hidden clean frames stay even after 24h');
  assert.equal(nextUnloadAt(frames, EDITOR_UNLOAD), Infinity, 'no idle timer armed when idleMs is Infinity');
  const overflow = [...frames, f('oldest', { hiddenAt: 0, lastShown: 0 }), f('older', { hiddenAt: 0, lastShown: 0.5 })];
  assert.deepEqual((await planUnload(overflow, 50, EDITOR_UNLOAD, clean)).sort(), ['older', 'oldest'], 'least recently shown clean frames unload beyond maxHidden=16');
});

test('explicit finite idleMs still unloads hidden clean frames after idleMs, not before', async () => {
  const timed = { idleMs: 10 * MIN, maxHidden: 16 };
  const frames = [f('shown', { shown: true }), f('a', { hiddenAt: 0 })];
  assert.deepEqual(await planUnload(frames, 9 * MIN, timed, clean), []);
  assert.deepEqual(await planUnload(frames, 10 * MIN, timed, clean), ['a']);
});

test('at most maxHidden hidden clean frames stay; the least recently shown go first', async () => {
  const policy = { idleMs: Infinity, maxHidden: 3 };
  const frames = [f('shown', { shown: true, lastShown: 50 }), ...['a', 'b', 'c', 'd', 'e'].map((k, i) => f(k, { lastShown: [10, 30, 20, 40, 45][i], hiddenAt: 49 }))];
  assert.deepEqual((await planUnload(frames, 50, policy, clean)).sort(), ['a', 'c']);
  assert.deepEqual(await planUnload(frames.slice(0, 4), 50, policy, clean), [], 'shown + 3 hidden: nothing');
});

test('unsaved, unknown and reviewed frames stay and do not use a clean slot', async () => {
  const state = { d1: true, d2: true, u: null, ...Object.fromEntries(Array.from({ length: 17 }, (_, i) => [`c${i}`, false])) };
  const frames = [f('shown', { shown: true, lastShown: 999 }), f('r', { review: true, lastShown: 998 }),
    ...Object.keys(state).map((k, i) => f(k, { lastShown: 900 - i }))];
  const asked = [];
  const out = await planUnload(frames, 1, EDITOR_UNLOAD, async (k) => { asked.push(k); return state[k]; });
  assert.deepEqual(out, ['c16'], 'the 16 most recent clean ones stay; d1, d2, u never count');
  assert.ok(!asked.includes('r') && !asked.includes('shown'));
});

test('frames already unloaded do not count and are not unloaded again', async () => {
  assert.deepEqual(await planUnload([f('shown', { shown: true }), f('gone', { live: false }), f('a'), f('b')], 1, EDITOR_UNLOAD, clean), []);
});

test('the next check is when the first hidden frame turns idle when timed eviction is enabled', () => {
  const timed = { idleMs: 10 * MIN, maxHidden: 16 };
  assert.equal(nextUnloadAt([f('shown', { shown: true }), f('a', { hiddenAt: 5 }), f('b', { hiddenAt: 3 }), f('c', { hiddenAt: 1, review: true })], timed), 3 + timed.idleMs);
  assert.equal(nextUnloadAt([f('shown', { shown: true })], timed), Infinity);
  assert.equal(nextUnloadAt([f('shown', { shown: true }), f('a', { hiddenAt: 5 })]), Infinity, 'default policy has no idle deadline');
});

// BG103-01: an unloaded tab is a candidate only when this page unloaded it
// clean; after a reload it may hold VS Code's backup of unsaved edits.
test('at a cap, candidates are loaded or unloaded-clean, least recently shown first', () => {
  const items = [f('shown', { shown: true, lastShown: 1 }), f('reloaded', { live: false, lastShown: 0 }), f('unloaded-clean', { live: false, cleanUnloaded: true, lastShown: 3 }),
    f('live-old', { lastShown: 2 }), f('live-new', { lastShown: 5 }), f('review', { review: true, lastShown: 0 })];
  assert.deepEqual(releaseOrder(items), ['live-old', 'unloaded-clean', 'live-new']);
  assert.deepEqual(releaseOrder([f('a', { live: false }), f('b', { live: false })]), [], 'unloaded without a clean unload: unknown');
});
