// Shortcut labels show arrows/Enter/Esc as symbols, not raw lower-case key names (#5).
import test from 'node:test';
import assert from 'node:assert/strict';
import { keyName } from '../../js/keylabel.js';

test('keyName maps arrows, Enter and Escape; letters upper-case; others pass through', () => {
  assert.equal(keyName('arrowup'), '↑');
  assert.equal(keyName('end'), 'End', 'FT60-02 ⌘End');
  assert.equal(keyName('arrowdown'), '↓');
  assert.equal(keyName('arrowleft'), '←');
  assert.equal(keyName('arrowright'), '→');
  assert.equal(keyName('enter'), '↵');
  assert.equal(keyName('escape'), 'Esc');
  assert.equal(keyName('d'), 'D');
  assert.equal(keyName(']'), ']');
  assert.equal(keyName('f5'), 'F5');
});

import { withTerminalAlias, displaySpec } from '../../js/keylabel.js';

test('non-Mac plain Mod shortcuts gain a Ctrl+Alt alias that is the displayed one (#4)', () => {
  assert.deepEqual(withTerminalAlias(['Mod+D']), ['Mod+D', 'Mod+Ctrl+D']);
  assert.deepEqual(withTerminalAlias(['Mod+T', 'Mod+Ctrl+T']), ['Mod+T', 'Mod+Ctrl+T']);
  assert.deepEqual(withTerminalAlias(['Mod+Shift+D']), ['Mod+Shift+D']);
  assert.deepEqual(withTerminalAlias(['Mod+B'], new Set(['Mod+Ctrl+B'])), ['Mod+B']);
  assert.equal(displaySpec(['Mod+D', 'Mod+Ctrl+D'], false), 'Mod+Ctrl+D');
  assert.equal(displaySpec(['Mod+Shift+D'], false), 'Mod+Shift+D');
  assert.equal(displaySpec(['Mod+D'], true), 'Mod+D');
});
