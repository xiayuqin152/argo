import test from 'node:test';
import assert from 'node:assert/strict';
import { DEFAULT_FONT, normalizeFontFamily, fontFamilyFor, zoomStep, pinchSize, zoomHint } from '../../js/termfont.js';

test('FT18-02: the default list ends with the Nerd symbols face before the generic family', () => {
  assert.match(DEFAULT_FONT, /"Symbols Nerd Font Mono", monospace$/);
  assert.equal(fontFamilyFor(''), DEFAULT_FONT);
});

test('FT18-02: the user font goes first, the default list stays behind it', () => {
  for (const [input, want] of [
    ['MesloLGS NF', '"MesloLGS NF"'],
    ['"FiraCode Nerd Font", Menlo', '"FiraCode Nerd Font", Menlo'],
    ['  JetBrains Mono ,, Menlo ', '"JetBrains Mono", Menlo'],
    ['等距更纱黑体 SC', '"等距更纱黑体 SC"'],
    ['', ''],
    ['   ', ''],
  ]) assert.equal(normalizeFontFamily(input), want, input);
  assert.equal(fontFamilyFor('MesloLGS NF'), '"MesloLGS NF", ' + DEFAULT_FONT);
});

test('FT18-02: text that is not a font-family list is refused, and falls back to the default', () => {
  for (const bad of ['Menlo; color: red', 'a{b}', '</style>', 'Men\nlo', 'x'.repeat(201), ',', 'a\\b']) {
    assert.equal(normalizeFontFamily(bad), null, JSON.stringify(bad));
    assert.equal(fontFamilyFor(bad), DEFAULT_FONT);
  }
});

test('FT38-03: ⌘= / ⌘- step one pixel within 10–24, ⌘0 drops the zoom', () => {
  assert.equal(zoomStep(14, 0, 1), 1);
  assert.equal(zoomStep(14, 1, -1), 0);
  assert.equal(zoomStep(14, 10, 1), 10, 'stops at 24');
  assert.equal(zoomStep(10, 0, -1), 0, 'stops at 10');
  assert.equal(zoomStep(14, 5, 0), 0);
});

test('FT38-03: a pinch scales its starting size to whole pixels within 10–24', () => {
  assert.equal(pinchSize(14, 1.5), 21);
  assert.equal(pinchSize(14, 0.74), 10);
  assert.equal(pinchSize(14, 3), 24);
  assert.equal(pinchSize(14, 0), 14, 'a bogus scale changes nothing');
  assert.equal(pinchSize(14, NaN), 14);
});

test('FT38-03: the hint names the size, the setting and how to go back', () => {
  assert.equal(zoomHint(13, 3), '字号 16（设置值 13）· ⌘0 还原');
  assert.equal(zoomHint(13, 0), '字号 13（设置值）');
});
