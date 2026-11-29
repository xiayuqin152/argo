import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

// Exercise the shipped opener with the existing pane API, without opening a
// browser or simulating the pane manager itself. The real registry/layout
// lifecycle is covered by e2e-session-vault on Chromium and WebKit.
function opener() {
  const panes = [], added = [], revealed = [], searches = [], notices = [], types = new Map();
  const app = { wsId: 'alpha', ui: { ctx: 'root:/alpha' } };
  let accept = true;
  const source = fs.readFileSync(new URL('../../js/session-vault.js', import.meta.url), 'utf8')
    .replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const sandbox = {
    app, allPanes: () => panes, toast: (m) => notices.push(m),
    registerPaneType: (kind, def) => types.set(kind, def),
    addPane: (leaf, options) => {
      added.push({ leaf: JSON.parse(JSON.stringify(leaf)), options: JSON.parse(JSON.stringify(options)) });
      if (!accept) return null;
      const pane = { key: `${leaf.k}:${leaf.id}`, search: (opts) => searches.push(opts) };
      panes.push(pane); return pane;
    },
    revealPane: (key, options) => revealed.push({ key, options: JSON.parse(JSON.stringify(options)) }),
  };
  vm.runInNewContext(source + '\nthis.open = openSessionVault;', sandbox);
  return { app, panes, added, revealed, searches, notices, types, open: sandbox.open, reject: () => { accept = false; } };
}

test('history opens a regular pane and repeated sidebar/search actions focus the same tab', () => {
  const h = opener();
  assert.equal(typeof h.types.get('session-vault')?.create, 'function', 'saved layouts use the normal pane registry');
  assert.equal(h.open(), true);
  assert.deepEqual(h.added, [{ leaf: { k: 'session-vault', id: 'alpha' }, options: { ctx: 'root:/alpha' } }]);
  // A history tab opened from another folder of this workspace is still the
  // same tab. revealPane owns switching back to its context.
  h.app.ui.ctx = 'root:/alpha/subdir';
  assert.equal(h.open({ focus: true, query: 'first prompt' }), true);
  assert.equal(h.open(), true);
  assert.equal(h.added.length, 1);
  assert.equal(h.panes.length, 1);
  assert.equal(h.revealed.length, 3);
  assert.ok(h.revealed.every((r) => r.key === 'session-vault:alpha' && r.options.focus === true));
  assert.equal(h.searches[1].query, 'first prompt');
  assert.equal(h.searches[2].query, undefined, 'plain reopen does not clear the search');
});

test('history identity belongs to the workspace, with no transcript content saved in the leaf', () => {
  const h = opener();
  h.open({ query: 'private transcript text' });
  h.app.wsId = 'beta'; h.app.ui.ctx = 'root:/beta';
  h.open();
  assert.deepEqual(h.added.map((a) => a.leaf), [{ k: 'session-vault', id: 'alpha' }, { k: 'session-vault', id: 'beta' }]);
  h.app.wsId = 'alpha';
  h.open();
  assert.equal(h.added.length, 2);
  assert.equal(h.revealed.at(-1).key, 'session-vault:alpha');
});

test('no workspace or unavailable context cannot create or reveal a history tab', () => {
  const h = opener();
  h.app.wsId = '';
  assert.equal(h.open(), false);
  assert.deepEqual(h.notices, ['先选择一个工作区']);
  assert.equal(h.added.length, 0);
  h.app.wsId = 'alpha'; h.app.ui.ctx = null; h.reject();
  assert.equal(h.open(), false);
  assert.equal(h.revealed.length, 0);
});
