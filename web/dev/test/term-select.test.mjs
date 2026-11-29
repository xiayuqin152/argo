import test from 'node:test';
import assert from 'node:assert/strict';
import { optionForcesSelection, selectDragHint, columnSelectNote } from '../../js/term-select.js';

// FT69-03: on the Mac, Option+drag is a column selection unless the program
// tracks the mouse; then it forces a local selection (TM-03).
test('optionForcesSelection: only a Mac pane with mouse reporting on', () => {
  for (const [mac, mouse, want] of [[true, true, true], [true, false, false], [false, true, false], [false, false, false]]) {
    assert.equal(optionForcesSelection(mac, mouse), want, `mac=${mac} mouse=${mouse}`);
  }
});

test('selectDragHint names the gesture that works in each mode', () => {
  assert.match(selectDragHint(true, false), /^⌥ 拖动：按列/);
  assert.match(selectDragHint(true, true), /^⌥ 拖动：强制选中文字/);
  assert.match(selectDragHint(false, false), /^Alt 拖动：按列/);
  assert.match(selectDragHint(false, true), /^Shift\+Alt 拖动：按列/);
});

test('columnSelectNote covers both mouse modes', () => {
  assert.match(columnSelectNote(true), /⌥ 拖动.*开启了鼠标.*强制选中/);
  assert.match(columnSelectNote(false), /Alt 拖动.*开启了鼠标.*Shift\+Alt/);
});
