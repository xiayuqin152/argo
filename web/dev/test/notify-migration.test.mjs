// node --test web/dev/test/ - skew_next F7: the old single `notify` switch
// migrates into the two switches without being written back at boot. Each
// "page boot" here evaluates the real web/js/state.js again over the same
// localStorage, so the test follows what a reload does.
import test from 'node:test';
import assert from 'node:assert/strict';

function storage(initial = {}) {
  const mem = new Map(Object.entries(initial));
  return {
    mem,
    getItem: (k) => (mem.has(k) ? mem.get(k) : null),
    setItem: (k, v) => { mem.set(k, String(v)); },
    removeItem: (k) => { mem.delete(k); },
    key: (i) => [...mem.keys()][i] ?? null,
    get length() { return mem.size; },
  };
}

let boots = 0;
async function boot(local) {
  globalThis.localStorage = local;
  globalThis.window = { localStorage: local, addEventListener() {}, removeEventListener() {} };
  // state.js and api.js register page-lifecycle listeners at import.
  globalThis.document ??= { addEventListener() {}, removeEventListener() {}, hidden: false, visibilityState: 'visible', querySelector: () => null };
  return import(`../../js/state.js?boot=${++boots}`);
}
const pair = (mod) => [mod.app.settings.notifyNeedsYou, mod.app.settings.notifyDone];
const saved = (local) => JSON.parse(local.getItem('loom.settings'));

test('a closed legacy switch stays closed across reloads before and after the first save', async () => {
  const local = storage({ 'loom.settings': JSON.stringify({ notify: false, termFont: 15 }) });
  const first = await boot(local);
  assert.deepEqual(pair(first), [false, false]);
  assert.equal(saved(local).notify, false, 'boot does not write: the legacy key is still the source');
  const second = await boot(local);
  assert.deepEqual(pair(second), [false, false], 'the same migration again: still closed');

  // The first save of any setting writes both switches and drops `notify`.
  second.saveSettings();
  assert.equal(saved(local).notifyNeedsYou, false);
  assert.equal(saved(local).notifyDone, false);
  assert.equal('notify' in saved(local), false);
  assert.equal(saved(local).termFont, 15);
  assert.deepEqual(pair(await boot(local)), [false, false]);
});

test('switches already stored are used as they are, never replaced by the defaults', async () => {
  const local = storage({ 'loom.settings': JSON.stringify({ notifyNeedsYou: false, notifyDone: true, notify: true }) });
  assert.deepEqual(pair(await boot(local)), [false, true], 'a stray legacy key does not migrate again');
});

test('an open legacy switch or no settings at all start both switches on', async () => {
  assert.deepEqual(pair(await boot(storage({ 'loom.settings': JSON.stringify({ notify: true }) }))), [true, true]);
  assert.deepEqual(pair(await boot(storage())), [true, true]);
});
