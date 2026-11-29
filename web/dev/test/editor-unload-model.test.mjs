import test from 'node:test';
import assert from 'node:assert/strict';
import { planUnload, nextUnloadAt, releaseOrder, EDITOR_UNLOAD } from '../../js/editor-unload-model.js';

const MIN = 60 * 1000;
const f = (key, o = {}) => ({ key, live: true, shown: false, review: false, hiddenAt: 0, lastShown: 0, ...o });
const clean = async () => false;

test('a hidden clean frame is unloaded after 10 minutes, not before', async () => {
  const frames = [f('shown', { shown: true }), f('a', { hiddenAt: 0 })];
  assert.deepEqual(await planUnload(frames, 9 * MIN, EDITOR_UNLOAD, clean), []);
  assert.deepEqual(await planUnload(frames, 10 * MIN, EDITOR_UNLOAD, clean), ['a']);
});

test('at most 3 hidden clean frames stay; the least recently shown go first', async () => {
  const frames = [f('shown', { shown: true, lastShown: 50 }), ...['a', 'b', 'c', 'd', 'e'].map((k, i) => f(k, { lastShown: [10, 30, 20, 40, 45][i], hiddenAt: 49 }))];
  assert.deepEqual((await planUnload(frames, 50, EDITOR_UNLOAD, clean)).sort(), ['a', 'c']);
  assert.deepEqual(await planUnload(frames.slice(0, 4), 50, EDITOR_UNLOAD, clean), [], 'shown + 3 hidden: nothing');
});

test('unsaved, unknown and reviewed frames stay and do not use a clean slot', async () => {
  const state = { d1: true, d2: true, u: null, x: false, y: false, z: false, w: false };
  const frames = [f('shown', { shown: true, lastShown: 99 }), f('r', { review: true, lastShown: 98 }),
    ...Object.keys(state).map((k, i) => f(k, { lastShown: 90 - i }))];
  const asked = [];
  const out = await planUnload(frames, 1, EDITOR_UNLOAD, async (k) => { asked.push(k); return state[k]; });
  assert.deepEqual(out, ['w'], 'x, y, z are the 3 most recent clean ones; d1, d2, u never count');
  assert.ok(!asked.includes('r') && !asked.includes('shown'));
});

test('frames already unloaded do not count and are not unloaded again', async () => {
  assert.deepEqual(await planUnload([f('shown', { shown: true }), f('gone', { live: false }), f('a'), f('b')], 1, EDITOR_UNLOAD, clean), []);
});

test('the next check is when the first hidden frame turns idle', () => {
  assert.equal(nextUnloadAt([f('shown', { shown: true }), f('a', { hiddenAt: 5 }), f('b', { hiddenAt: 3 }), f('c', { hiddenAt: 1, review: true })]), 3 + EDITOR_UNLOAD.idleMs);
  assert.equal(nextUnloadAt([f('shown', { shown: true })]), Infinity);
});

// BG103-01: an unloaded tab is a candidate only when this page unloaded it
// clean; after a reload it may hold VS Code's backup of unsaved edits.
test('at a cap, candidates are loaded or unloaded-clean, least recently shown first', () => {
  const items = [f('shown', { shown: true, lastShown: 1 }), f('reloaded', { live: false, lastShown: 0 }), f('unloaded-clean', { live: false, cleanUnloaded: true, lastShown: 3 }),
    f('live-old', { lastShown: 2 }), f('live-new', { lastShown: 5 }), f('review', { review: true, lastShown: 0 })];
  assert.deepEqual(releaseOrder(items), ['live-old', 'unloaded-clean', 'live-new']);
  assert.deepEqual(releaseOrder([f('a', { live: false }), f('b', { live: false })]), [], 'unloaded without a clean unload: unknown');
});
