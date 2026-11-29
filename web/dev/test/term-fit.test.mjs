import test from 'node:test';
import assert from 'node:assert/strict';
import { register } from 'node:module';

register(new URL('./support/vendor-stub-loader.mjs', import.meta.url));
const { proposeOverlayDimensions, OverlayScrollbarFitAddon } = await import('../../js/term-fit.js');

function fixture({ width = 861, height = 812, cellW = 8, cellH = 16, padX = 4, padY = [6, 2] } = {}) {
  const parent = { parent: true };
  const element = { parentElement: parent };
  const term = { options: { scrollback: 5000 }, element, _core: { _renderService: { dimensions: { css: { cell: { width: cellW, height: cellH } } } } } };
  const styles = new Map([
    [parent, { height: `${height}px`, width: `${width}px` }],
    [element, { 'padding-top': `${padY[0]}px`, 'padding-bottom': `${padY[1]}px`, 'padding-left': `${padX}px`, 'padding-right': `${padX}px` }],
  ]);
  return [term, (el) => ({ getPropertyValue: (key) => styles.get(el)[key] })];
}

test('overlay scrollbar leaves its 14px available to terminal columns', () => {
  assert.deepEqual(proposeOverlayDimensions(...fixture()), { cols: 106, rows: 50 });
  // Stock FitAddon would floor((861 - 8 - 14) / 8) = 104.
  assert.notDeepEqual(proposeOverlayDimensions(...fixture()), { cols: 104, rows: 50 });
});

test('fit keeps stock integer measurement, minimum grid and custom padding', () => {
  assert.deepEqual(proposeOverlayDimensions(...fixture({ width: 100.9, height: 100.9, padX: 7, padY: [3, 5] })), { cols: 10, rows: 5 });
  assert.deepEqual(proposeOverlayDimensions(...fixture({ width: 1, height: 1 })), { cols: 2, rows: 1 });
});

test('unmounted terminals and unmeasured cells do not propose a grid', () => {
  assert.equal(proposeOverlayDimensions({}, () => { throw Error('must not measure'); }), undefined);
  const [term, styleOf] = fixture({ cellW: 0 });
  assert.equal(proposeOverlayDimensions(term, styleOf), undefined);
});

test('the addon exposes the overlay proposal through FitAddon', () => {
  const addon = new OverlayScrollbarFitAddon();
  const [term, styleOf] = fixture();
  addon._terminal = term;
  const original = globalThis.window;
  globalThis.window = { getComputedStyle: styleOf };
  try { assert.deepEqual(addon.proposeDimensions(), { cols: 106, rows: 50 }); }
  finally { if (original === undefined) delete globalThis.window; else globalThis.window = original; }
});
