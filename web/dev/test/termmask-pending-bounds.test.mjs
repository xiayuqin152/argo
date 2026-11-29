import test from 'node:test';
import assert from 'node:assert/strict';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { TermMask } from '../../js/termmask.js';
import { api } from '../../js/api.js';

const write = (term, data) => new Promise(resolve => term.write(data, resolve));
function fixture(t, scrollback, cols = 80, rows = 24) {
  const previous = globalThis.window;
  globalThis.window = { loomNative: { presentation: true } };
  const term = new Terminal({ cols, rows, scrollback, allowProposedApi: true });
  const mask = new TermMask({ term });
  t.after(() => {
    mask.dispose(); term.dispose();
    if (previous === undefined) delete globalThis.window; else globalThis.window = previous;
  });
  return { term, mask };
}

test('trimmed wrapped history never asks xterm for a row outside its physical length', async t => {
  const { term, mask } = fixture(t, 32, 40, 4);
  await write(term, 'x'.repeat(40 * 40));
  const buffer = term.buffer.active, getLine = buffer.getLine.bind(buffer);
  assert.equal(buffer.length, 36);
  assert.equal(getLine(0).isWrapped, true);
  buffer.getLine = y => {
    assert.ok(y >= 0 && y < buffer.length, `mask requested row ${y} outside physical length ${buffer.length}`);
    return getLine(y);
  };
  t.after(() => { buffer.getLine = getLine; });
  const result = mask.touched(term, 0);
  assert.equal(result.lines.length, 1);
  assert.equal(result.lines[0].text, 'x'.repeat(buffer.length * term.cols));
});

test('an overlapping pending viewport covers its newly revealed row', async t => {
  const { term, mask } = fixture(t, 32, 40, 4);
  await write(term, 'x'.repeat(40 * 40));
  for (const y of [10, 11]) {
    term.scrollToLine(y); mask.scroll();
    for (let row = y; row < y + term.rows; row++) {
      assert.ok([...mask.decos].some(d => d.rough && !d.marker.isDisposed &&
        d.marker.line === row && d.options.x === 0 && d.options.width === term.cols),
      `newly revealed unknown row ${row} must be covered`);
    }
  }
});

test('pending viewport protection does not traverse every historical decoration', async t => {
  t.mock.method(api, 'redactSpans', async lines => ({ spans: lines.map(line => line.startsWith('TOKEN=') ? [[6, 14]] : []) }));
  const { term, mask } = fixture(t, 1024);
  for (const history of [256, 1024]) {
    mask.clear(); term.reset(); term.options.scrollback = history;
    await write(term, 'TOKEN=abcd1234\r\n'.repeat(history));
    await mask.scan();
    assert.equal(mask.decos.size, history);
    mask.done = 0; // a new full scan is pending, with precise history retained
    term.scrollToLine(20);
    const iterate = mask.decos[Symbol.iterator].bind(mask.decos);
    let visited = 0;
    mask.decos[Symbol.iterator] = function* () {
      for (const d of iterate()) {
        assert.ok(++visited <= term.rows * 8, 'synchronous protection traversed historical decorations outside the viewport');
        yield d;
      }
    };
    try { mask.scroll(); } finally { delete mask.decos[Symbol.iterator]; }
    assert.equal(visited, 0);
  }
});

for (const scrollback of [5000, 10000, 20000]) {
  test(`pending scroll bounds synchronous wrapped reads to the viewport at N=${scrollback}`, { timeout: 8000 }, async t => {
    const { term, mask } = fixture(t, scrollback);
    await write(term, 'x'.repeat(term.cols * (scrollback + term.rows + 2)));
    const buffer = term.buffer.active, getLine = buffer.getLine.bind(buffer);
    let cells = 0;
    const bound = 8 * (term.rows + 1) * term.cols;
    buffer.getLine = y => {
      assert.ok(y >= 0 && y < buffer.length, 'physical buffer boundary');
      const line = getLine(y), getCell = line.getCell.bind(line);
      line.getCell = (...args) => {
        assert.ok(++cells <= bound, 'pending scroll must not decode the whole wrapped history');
        return getCell(...args);
      };
      return line;
    };
    t.after(() => { buffer.getLine = getLine; });
    for (const y of [100, 200, 0]) {
      cells = 0;
      term.scrollToLine(y); mask.scroll();
      assert.ok(cells > 0 && cells <= bound);
      for (let row = y; row < y + term.rows; row++) {
        assert.ok([...mask.decos].some(d => d.rough && !d.marker.isDisposed &&
          d.marker.line === row && d.options.x === 0 && d.options.width === term.cols),
        'unknown wrapped context is covered before a later frame or API answer');
      }
      console.log(JSON.stringify({ scrollback, viewport: y, cells, bound }));
    }
    assert.equal(term.options.scrollback, scrollback);
    assert.equal(buffer.length, scrollback + term.rows);
  });
}
