import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { extractText } from '../../js/termexport-model.js';

const capture = JSON.parse(fs.readFileSync(new URL('./fixtures/stdout-resize-capture.json', import.meta.url)));
const write = (term, data) => new Promise(resolve => term.write(data, resolve));
const text = term => extractText(term.buffer.active, term.cols);
// Reconstruct only columns the renderer can paint. Keeping overflow in the
// backing cells/export alone must not satisfy a completed-output assertion.
function visibleText(term) {
  const buffer = term.buffer.active, lines = [];
  for (let i = 0; i < buffer.length; i++) {
    const line = buffer.getLine(i), value = line.translateToString(false, 0, term.cols);
    if (line.isWrapped && lines.length) lines[lines.length - 1] += value;
    else lines.push(value);
  }
  return lines.map(line => line.trimEnd()).join('\n').trimEnd();
}
function terminal(t, cols = 20, rows = 6, scrollback = 5000) {
  const term = new Terminal({ cols, rows, scrollback, allowProposedApi: true });
  t.after(() => term.dispose());
  return term;
}

test('real 119-byte stdout stays complete in live, resume and original-geometry replay', { timeout: 5000 }, async t => {
  const { raw, sizes, expected } = capture.stdout;
  assert.equal(Buffer.byteLength(raw), 119);
  assert.deepEqual(sizes.map(s => s.offset), [106, 119]);
  for (const n of [5000, 10000, 20000]) {
    const live = terminal(t, 20, 4, n);
    await write(live, raw.slice(0, 106)); live.resize(10, 4);
    await write(live, raw.slice(106));
    assert.equal(text(live), expected);
    assert.equal(visibleText(live), expected);
    live.resize(20, 4);
    assert.equal(text(live), expected);
    await write(live, ''); // The captured resume starts at end=119, with no new bytes.
    assert.equal(text(live), expected);
    const fresh = terminal(t, 20, 4, n);
    let offset = 0;
    for (const size of sizes) {
      await write(fresh, raw.slice(offset, size.offset));
      fresh.resize(size.cols, size.rows); offset = size.offset;
    }
    await write(fresh, raw.slice(offset));
    assert.equal(text(fresh), expected);
    assert.equal(visibleText(fresh), expected);
    assert.equal(fresh._core._bufferService.buffer.lines.maxLength, n + 4);
    await write(live, 'LATER0\r\nLATER1\r\nLATER2\r\nLATER3\r\n');
    const buffer = live.buffer.normal;
    assert.ok(Array.from({ length: buffer.baseY }, (_, y) => buffer.getLine(y).translateToString(true)).some(s => s.includes('abcdefghijklmnopqrst')));
  }
});

test('live and saved cursor append at non-divisor widths and pending-wrap boundaries', { timeout: 5000 }, async t => {
  for (const [input, cols] of [['abcdefghijklmnopqrstuvwxy', 13], ['abcdefghijklmnopqr', 10], ['abcdefghijklmnopqrst', 10]]) {
    for (const saved of [false, true]) {
      const term = terminal(t);
      await write(term, input + (saved ? '\x1b7' : ''));
      term.resize(cols, 6);
      await write(term, (saved ? '\x1b8' : '') + '!');
      assert.equal(text(term), input + '!');
      term.resize(20, 6);
      assert.equal(text(term), input + '!');
      await write(term, '?');
      assert.equal(text(term), input + '!?');
    }
  }
  const term = terminal(t);
  await write(term, 'abcdefghijklmnopqrst\x1b7');term.resize(10, 6);
  await write(term, '\x1b8!\x1b8?');
  assert.equal(text(term), 'abcdefghijklmnopqrst?');
});

test('successive grid and settings changes retain live/saved columns', { timeout: 5000 }, async t => {
  const term = terminal(t);
  await write(term, 'abcdefghijklmnopqr\x1b7');
  for (const [cols, rows] of [[10, 6], [10, 8], [13, 8], [7, 4], [20, 6]]) term.resize(cols, rows);
  for (const n of [10000, 20000, 5000]) {
    term.options.scrollback = n;
    assert.equal(term._core._bufferService.buffer.lines.maxLength, n + 6);
  }
  await write(term, '\x1b8!');
  assert.equal(text(term), 'abcdefghijklmnopqr!');
});

test('real Bash SIGWINCH redraw and multiline editing work across arbitrary byte chunks', { timeout: 5000 }, async t => {
  const single = terminal(t, 27);
  const at = capture.bash.raw.indexOf(capture.bash.redraw);
  await write(single, capture.bash.raw.slice(0, at)); single.resize(13, 6);
  await write(single, capture.bash.raw.slice(at)); single.resize(27, 6);
  assert.equal(text(single), 'p$ echo readline-ok\nreadline-ok\np$');
  for (const split of [false, true]) {
    const term = terminal(t, 20, 8);
    for (const event of capture.bashEvents) {
      if (!event.write) term.resize(event.resize, 8);
      else if (split) for (const byte of event.write) await write(term, byte);
      else await write(term, event.write);
    }
    assert.equal(text(term), 'p$ echo ABCDEFGHIJKLMNOPQRSTzUV!\nABCDEFGHIJKLMNOPQRSTzUV!\np$ #echo readline-ok\np$ exit\nexit');
    assert.equal(visibleText(term), text(term));
  }
});

test('a final CRLF and partial erase retain all cells outside the requested erase', { timeout: 5000 }, async t => {
  const done = terminal(t);
  await write(done, 'abcdefghijklmnopqrstuvwxy'); done.resize(10, 6);
  await write(done, '\r\n');
  assert.equal(text(done), 'abcdefghijklmnopqrstuvwxy');
  assert.equal(visibleText(done), 'abcdefghijklmnopqrstuvwxy');
  done.resize(20, 6);
  assert.equal(text(done), 'abcdefghijklmnopqrstuvwxy');
  const erase = terminal(t);
  await write(erase, 'abcdefghijklmnopqr'); erase.resize(10, 6);
  await write(erase, '\r\x1b[1J'); // ED1 clears only the first cell, not k..r.
  erase.resize(20, 6);
  assert.equal(text(erase), ' bcdefghijklmnopqr');
  await write(erase, '\r\x1b[2KNEW');
  assert.equal(text(erase), 'NEW');
  const prefix = terminal(t);
  await write(prefix, 'abcdefghijklmnopqr'); prefix.resize(10, 6);
  await write(prefix, '\r\x1b[10G\x1b[1K');
  assert.equal(text(prefix), '          klmnopqr');
  const clearedSaved = terminal(t);
  await write(clearedSaved, 'abcdefghijklmnopqr\x1b7'); clearedSaved.resize(10, 6);
  await write(clearedSaved, '\r\x1b[2K\x1b8!');
  assert.equal(text(clearedSaved), '         !');
});

test('normal saved cursor survives alternate resize; alternate remains viewport-only', { timeout: 5000 }, async t => {
  const term = terminal(t);
  await write(term, 'abcdefghijklmnopqr\x1b[?1049hALT'); term.resize(10, 6);
  assert.equal(term.buffer.active.type, 'alternate');
  assert.equal(term.buffer.active.length, 6);
  assert.equal(term._core._bufferService.buffer.lines.maxLength, 6);
  await write(term, '\x1b[?1049l!');
  assert.equal(text(term), 'abcdefghijklmnopqr!');
});

test('reading viewport and marker stay on the same history while deferred rows reflow', { timeout: 5000 }, async t => {
  const term = terminal(t);
  await write(term, Array.from({ length: 30 }, (_, i) => `ROW${i}\r\n`).join(''));
  const marker = term.registerMarker(-10); term.scrollToLine(marker.line);
  const anchor = term.buffer.normal.getLine(term.buffer.normal.viewportY).translateToString(true);
  await write(term, 'abcdefghijklmnopqrstuvwxy'); term.resize(13, 6);
  await write(term, '!\r\n');
  assert.equal(term.buffer.normal.getLine(marker.line).translateToString(true), anchor);
  assert.equal(term.buffer.normal.getLine(term.buffer.normal.viewportY).translateToString(true), anchor);
  assert.ok(text(term).endsWith('abcdefghijklmnopqrstuvwxy!'));
});

test('wide/combined cells retain text and attributes while repacking', { timeout: 5000 }, async t => {
  const term = terminal(t), input = 'abc中def中ghi中jkl中e\u0301';
  await write(term, '\x1b[31m' + input + '\x1b7');term.resize(9, 6);
  await write(term, '\x1b8!');
  assert.equal(text(term), input + '!');
  assert.equal(term.buffer.normal.getLine(0).getCell(0).getFgColor(), 1);
  term.resize(20, 6); await write(term, '?');
  assert.equal(text(term), input + '!?');
});

test('capacity trimming, public clear and reset retire old deferred rows', { timeout: 5000 }, async t => {
  const small = terminal(t, 20, 3, 2);
  await write(small, 'OLD0\r\nOLD1\r\nOLD2\r\nabcdefghijklmnopqrstuvwxy'); small.resize(10, 3);
  await write(small, '!NEXT\r\nDONE\r\n');
  assert.equal(small.buffer.normal.length, 5);
  assert.ok(text(small).endsWith('abcdefghijklmnopqrstuvwxy!NEXT\nDONE'));
  const clear = terminal(t);
  await write(clear, 'ONE\r\nTWO\r\nabcdefghijklmnopqr\x1b7'); clear.resize(10, 6);
  clear.clear(); await write(clear, '!');
  assert.equal(text(clear), 'abcdefghijklmnopqr!');
  clear.reset(); await write(clear, 'NEW');
  assert.equal(text(clear), 'NEW');
});

test('very narrow reflow trims a long active line without an argument-count limit', { timeout: 5000 }, async t => {
  const term = terminal(t, 2000, 6, 128);
  await write(term, 'x'.repeat(2000 * 128 - 1)); term.resize(2, 6);
  const buffer = term._core._bufferService.buffer;
  const proto = Object.getPrototypeOf(buffer.lines.get(0)), Constructor = proto.constructor;
  let allocated = 0;
  proto.constructor = function (...args) { allocated++; return Reflect.construct(Constructor, args); };
  try { await write(term, '!'); }
  finally { proto.constructor = Constructor; }
  assert.equal(term.buffer.normal.length, 134);
  assert.equal(text(term), 'x'.repeat(267) + '!');
  assert.ok(allocated <= buffer.lines.maxLength, `deferred row allocation ${allocated} exceeds retained capacity ${buffer.lines.maxLength}`);
});

test('reused deferred rows clear old attributes and preserve cursors/markers across a smaller cap and alternate screen', { timeout: 5000 }, async t => {
  const prefix = '\x1b[38;2;1;2;3;48;2;4;5;6;4:3me\u0301'.repeat(1000) + '\x1b[0m';
  const input = prefix + 'a'.repeat(2000);
  const cells = term => Array.from({ length: term.buffer.normal.length }, (_, y) => {
    const line = term.buffer.normal.getLine(y);
    return { wrapped: line.isWrapped, cells: Array.from({ length: term.cols }, (_, x) => {
      const cell = line.getCell(x);
      return [cell.getChars(), cell.getWidth(), cell.fg, cell.bg, cell.extended.ext];
    }) };
  });
  for (const cols of [2, 7, 13]) for (const alternate of [false, true]) {
    const term = terminal(t, 80, 6, 5000), native = terminal(t, cols, 6, 25);
    const trimmed = term.registerMarker(0);
    await write(term, input + '\x1b7');
    const kept = term.registerMarker(0);
    if (alternate) await write(term, '\x1b[?1049hALT');
    term.resize(cols, 6); term.options.scrollback = 25;
    if (alternate) {
      assert.equal(term.buffer.alternate.length, 6);
      await write(term, '\x1b[?1049l');
    }
    // The lower cap drops seven original 80-column physical rows before
    // normalization: 3000 - 7*80 = 2440 retained cells. Only plain 'a' cells
    // survive at the final narrow width. Native parsing is an independent
    // oracle for their cells, wrap boundaries, saved cursor and last marker.
    await write(native, 'a'.repeat(2440 - 39));
    const nativeKept = native.registerMarker(0);
    await write(native, 'a'.repeat(39) + '\x1b7');
    await write(term, '!\x1b8?'); await write(native, '!\x1b8?');
    assert.deepEqual(cells(term), cells(native), `native cells at cols=${cols}, alternate=${alternate}`);
    assert.equal(text(term), text(native));
    assert.deepEqual([term.buffer.normal.cursorX, term.buffer.normal.cursorY], [native.buffer.normal.cursorX, native.buffer.normal.cursorY]);
    assert.equal(trimmed.isDisposed, true);
    assert.equal(kept.isDisposed, false);
    assert.equal(kept.line, nativeKept.line);
    assert.equal(term.buffer.normal.length, 31);
    kept.dispose(); nativeKept.dispose();
  }
});
