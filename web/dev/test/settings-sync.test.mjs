// Two windows of one origin share `loom.settings`. A save writes only the
// fields this window changed, merged into the record it reads at save time, so
// another window's settings (the global sidebar width was the visible case)
// are not rolled back; the other window's save reaches this page through the
// storage event and the layout redraw signal.
// node --test web/dev/test/settings-sync.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';

const KEY = 'loom.settings';

function makeStorage(initial = {}) {
  const data = new Map(Object.entries(initial));
  let fail = null;
  return {
    getItem: (k) => (data.has(k) ? data.get(k) : null),
    setItem: (k, v) => { if (fail) throw new Error('quota exceeded'); data.set(k, String(v)); },
    removeItem: (k) => data.delete(k),
    fail(fn) { fail = fn; },
    raw: data,
  };
}

test('another window saving settings cannot roll back the global sidebar width', async () => {
  const storage = makeStorage({ [KEY]: JSON.stringify({ sidebarWidth: 280, termFont: 14 }) });
  const listeners = new Map();
  const prevWin = globalThis.window, prevDoc = globalThis.document, prevLS = globalThis.localStorage;
  globalThis.localStorage = storage;
  globalThis.window = { localStorage: storage, addEventListener: (ev, fn) => listeners.set(ev, fn), loomNative: {} };
  globalThis.document = { addEventListener: (ev, fn) => listeners.set('document:' + ev, fn), hidden: false, visibilityState: 'visible', getElementById: () => null };
  try {
    const { bus } = await import('../../js/util.js');
    const state = await import(`../../js/state.js?settings-sync-${Date.now()}`);
    const stored = () => JSON.parse(storage.getItem(KEY));
    const external = [];
    const off = bus.on('settings-external', (p) => external.push(p));
    try {
      // This window drags the sidebar: only that field is written.
      state.app.settings.sidebarWidth = 420;
      state.saveSettings();
      assert.deepEqual(stored(), { sidebarWidth: 420, termFont: 14 });

      // Another window changed the font: its storage event lands here, updates
      // this page and asks the layout to redraw the fields it carries.
      const other = JSON.stringify({ sidebarWidth: 420, termFont: 16 });
      storage.raw.set(KEY, other);
      listeners.get('storage')({ key: KEY, newValue: other });
      assert.equal(state.app.settings.termFont, 16, 'other window value reached this page');
      assert.deepEqual(external.at(-1), { keys: ['termFont'] });
      assert.equal(stored().sidebarWidth, 420, 'the storage event does not rewrite the record');

      // A page that missed the event still cannot roll the width back: its save
      // merges only its own field into the record it reads now.
      storage.raw.set(KEY, JSON.stringify({ sidebarWidth: 500, termFont: 16 }));
      state.app.settings.termFont = 18;
      state.saveSettings();
      assert.equal(stored().sidebarWidth, 500, 'stale page kept the other window width');
      assert.equal(state.app.settings.sidebarWidth, 500, 'the page adopts the record it wrote');
      assert.equal(stored().termFont, 18);

      // A local change that is not saved yet survives another window's update
      // of different fields, and is the only extra field the next save writes.
      state.app.settings.termLineHeight = 1.5;
      const newer = JSON.stringify({ sidebarWidth: 510, termFont: 18 });
      storage.raw.set(KEY, newer);
      listeners.get('storage')({ key: KEY, newValue: newer });
      assert.equal(state.app.settings.sidebarWidth, 510);
      assert.equal(state.app.settings.termLineHeight, 1.5, 'pending local edit was not overwritten');
      assert.ok(external.at(-1).keys.includes('sidebarWidth'));
      state.saveSettings();
      assert.deepEqual(stored(), { sidebarWidth: 510, termFont: 18, termLineHeight: 1.5 });
    } finally { off(); }
  } finally {
    globalThis.window = prevWin; globalThis.document = prevDoc; globalThis.localStorage = prevLS;
  }
});

test('a refused write keeps the pending fields for the next save', async () => {
  const storage = makeStorage({ [KEY]: JSON.stringify({ sidebarWidth: 280, termFont: 14 }) });
  const listeners = new Map();
  const prevWin = globalThis.window, prevDoc = globalThis.document, prevLS = globalThis.localStorage;
  globalThis.localStorage = storage;
  globalThis.window = { localStorage: storage, addEventListener: (ev, fn) => listeners.set(ev, fn), loomNative: {} };
  globalThis.document = { addEventListener: (ev, fn) => listeners.set('document:' + ev, fn), hidden: false, visibilityState: 'visible', getElementById: () => null };
  try {
    const { bus } = await import('../../js/util.js');
    const state = await import(`../../js/state.js?settings-sync-refused-${Date.now()}`);
    const errors = [];
    const off = bus.on('settings-save-error', (p) => errors.push(p));
    const saves = [];
    const offSave = bus.on('settings', (s, meta) => saves.push(meta));
    try {
      storage.fail((key) => key === KEY);
      state.app.settings.sidebarWidth = 420;
      state.saveSettings();
      assert.equal(errors.length, 1);
      assert.match(errors[0].message, /浏览器拒绝保存设置/);
      assert.equal(storage.getItem(KEY), JSON.stringify({ sidebarWidth: 280, termFont: 14 }));
      assert.equal(state.app.settings.sidebarWidth, 420, 'the edit still applies to this page');
      assert.deepEqual(saves.at(-1), { persisted: false });
      storage.fail(null);
      state.saveSettings();
      assert.equal(JSON.parse(storage.getItem(KEY)).sidebarWidth, 420, 'the retry writes the pending field');
      assert.deepEqual(saves.at(-1), { persisted: true });
    } finally { off(); offSave(); }
  } finally {
    globalThis.window = prevWin; globalThis.document = prevDoc; globalThis.localStorage = prevLS;
  }
});
