import test from 'node:test';
import assert from 'node:assert/strict';
import { collapseEditorWhenNarrow, persistableUi, codeColumnVisible, staleLayoutWrite, NARROW_EDITOR_PX, sidebarWidth, SIDEBAR_DEFAULT_PX } from '../../js/layout-model.js';

test('narrow window opens the editor collapsed without changing the stored choice', () => {
  const ui = { codeHidden: false };
  assert.equal(collapseEditorWhenNarrow(ui, NARROW_EDITOR_PX - 1, false), true);
  assert.equal(ui.codeHidden, true);
  assert.equal(persistableUi(ui).codeHidden, false);
  assert.equal('codeNarrowAuto' in persistableUi(ui), false);
});

test('wide window, explicit user choice, focus mode and stored collapse are left alone', () => {
  for (const [ui, w, chose] of [[{ codeHidden: false }, NARROW_EDITOR_PX, false], [{ codeHidden: false }, 800, true], [{ codeHidden: false, codeFocused: true }, 800, false]]) {
    assert.equal(collapseEditorWhenNarrow(ui, w, chose), false);
    assert.equal(ui.codeHidden, false);
  }
  const stored = { codeHidden: true };
  assert.equal(collapseEditorWhenNarrow(stored, 800, false), false);
  assert.equal(persistableUi(stored).codeHidden, true);
});

test('zero projects render no editor column and never rewrite the stored layout', () => {
  const ui = { codeHidden: false };
  assert.equal(codeColumnVisible(ui, 0), false);
  assert.equal(codeColumnVisible(ui, 1), true);
  const hidden = { codeHidden: true };
  assert.equal(codeColumnVisible(hidden, 3), false);
  // The decision is view-time only: project count alone turns the column back on.
  assert.equal(codeColumnVisible({ codeHidden: false }, 2), true);
  assert.equal('codeHidden' in ui && ui.codeHidden, false);
});


test('a tab without local layout edits does not overwrite a newer tab layout', () => {
  const base = { storedAt: 200, lastWriteAt: 100, fingerprint: 'same', lastFingerprint: 'same' };
  assert.equal(staleLayoutWrite(base), true);
  assert.equal(staleLayoutWrite({ ...base, fingerprint: 'edited' }), false);
  // Our own write has the same timestamp: persist it (idempotent), never skip.
  assert.equal(staleLayoutWrite({ ...base, storedAt: 100 }), false);
  // No known baseline yet: write, never drop the first layout.
  assert.equal(staleLayoutWrite({ ...base, lastFingerprint: '' }), false);
  assert.equal(staleLayoutWrite(), false);
});

test('WOW-10: the default sidebar width gives way on a narrow window; a dragged width is kept', () => {
  for (const [saved, vw, want] of [
    [SIDEBAR_DEFAULT_PX, 1440, 280], [SIDEBAR_DEFAULT_PX, 1100, 242], [SIDEBAR_DEFAULT_PX, 900, 208], [SIDEBAR_DEFAULT_PX, 600, 208],
    [undefined, 1000, 220], [NaN, 1000, 220], // an unreadable stored width is the default
    [300, 900, 300], [200, 1440, 200], // the user's drag wins at every width
  ]) assert.equal(sidebarWidth(saved, vw), want, `${saved} @ ${vw}`);
});
