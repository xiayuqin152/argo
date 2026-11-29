import test from 'node:test';
import assert from 'node:assert/strict';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { extractText } from '../../js/termexport-model.js';

const write = (term, data) => new Promise(resolve => term.write(data, resolve));
const text = term => extractText(term.buffer.normal, term.cols);
function terminal(t) {
  const term = new Terminal({ cols: 20, rows: 6, scrollback: 5000, allowProposedApi: true });
  t.after(() => term.dispose());
  return term;
}

function validCellWidths(term) {
  const buffer = term.buffer.normal;
  for (let y = 0; y < buffer.length; y++) {
    const line = buffer.getLine(y);
    for (let x = 0; x < term.cols; x++) {
      const width = line.getCell(x).getWidth();
      if (width === 0) {
        assert.ok(x > 0, `orphan continuation at ${x},${y}`);
        assert.equal(line.getCell(x - 1).getWidth(), 2);
      } else if (width === 2) {
        assert.ok(x + 1 < term.cols, `wide lead at right edge ${x},${y}`);
        assert.equal(line.getCell(x + 1).getWidth(), 0);
      } else assert.equal(width, 1);
    }
  }
}

// Original sequences from independent review t1116-060536-b61f25ea,
// control-after-grow.mjs. Legal new-grid columns must not wrap into old text.
for (const [name, operation] of [['CUP', ''], ['ICH', '\x1b[@'], ['DCH', '\x1b[P']]) {
  test(`grow after deferred shrink: ${name} addresses the new blank columns`, { timeout: 3000 }, async t => {
    const term = terminal(t), input = 'abcdefghijklmnopqr';
    await write(term, input); term.resize(10, 6); term.resize(40, 6);
    await write(term, '\x1b[30G' + operation);
    assert.equal(text(term), input, 'editing blank column 30 preserves the old body');
    await write(term, '!');
    assert.equal(text(term), input + ' '.repeat(11) + '!');
    assert.equal(term.buffer.normal.getLine(0).translateToString(true, 0, 40), text(term));
    for (let x = 18; x < 29; x++) assert.equal(term.buffer.normal.getLine(0).getCell(x).getWidth(), 1, `blank at ${x}`);
    assert.equal(term.buffer.normal.cursorX, 30);
  });
}

test('expanded capacity adds no padding to wrapped ASCII, wide or combining text', { timeout: 5000 }, async t => {
  for (const input of ['abcdefghijklmnopqrstuvwxy', '中'.repeat(9), 'a'.repeat(19) + '中tail', 'abc中def中ghi中jkl中e\u0301']) {
    for (const narrow of [2, 9, 13]) {
      const term = terminal(t);
      await write(term, input + '\x1b7');
      for (const cols of [narrow, 40, 30, 50]) {
        term.resize(cols, 6);
        assert.equal(text(term), input, `no capacity padding at ${cols} for ${input}`);
      }
      await write(term, '\x1b8!\r\n');
      assert.equal(text(term), input + '!');
      validCellWidths(term);
    }
  }
});

test('new columns contain width-one gaps before CJK, combining text and a right-edge wrap', { timeout: 3000 }, async t => {
  for (const [column, output, gap] of [[30, '中e\u0301', 11], [40, '中', 21]]) {
    const term = terminal(t), input = '中'.repeat(9);
    await write(term, input); term.resize(9, 6); term.resize(40, 6);
    await write(term, `\x1b[${column}G` + output + '\r\n');
    assert.equal(text(term), input + ' '.repeat(gap) + output);
    validCellWidths(term);
  }
});

test('new-column addressing extends the last row without expanding its wrapped prefix', { timeout: 5000 }, async t => {
  for (const [input, tailCells] of [['abcdefghijklmnopqrstuvwxy', 5], ['a'.repeat(19) + '中tail', 6]]) {
    for (const control of ['', '\x1b[@', '\x1b[P', '\x1b[X']) {
      const term = terminal(t);
      await write(term, input); term.resize(9, 6); term.resize(40, 6);
      await write(term, '\x1b[30G' + control);
      assert.equal(text(term), input);
      await write(term, '!\r\n');
      assert.equal(text(term), input + ' '.repeat(29 - tailCells) + '!');
    }
  }
});

test('in-row insert/delete preserve the wrapped continuation after capacity grows', { timeout: 3000 }, async t => {
  for (const [control, expected] of [['\x1b[5@', 'abcdefghijklmnopqr!    stuvwxy'], ['\x1b[2P', 'abcdefghijklmnopqr! uvwxy']]) {
    const term = terminal(t);
    await write(term, 'abcdefghijklmnopqrstuvwxy'); term.resize(10, 6); term.resize(40, 6);
    await write(term, '\x1b[1;19H' + control + '!');
    assert.equal(text(term), expected);
  }
});

test('a saved cursor in grown blank columns survives later narrow/wide grids and N', { timeout: 3000 }, async t => {
  const term = terminal(t), input = 'abcdefghijklmnopqr';
  await write(term, input); term.resize(10, 6); term.resize(40, 6);
  await write(term, '\x1b[30G\x1b7');
  term.resize(7, 6); term.resize(50, 6);
  for (const n of [10000, 20000, 5000]) term.options.scrollback = n;
  await write(term, '\x1b8!\r\n');
  assert.equal(text(term), input + ' '.repeat(11) + '!');
  assert.equal(term._core._bufferService.buffer.lines.maxLength, 5006);
});

// Independent rereview t1116-063530-cf4112b5: the next wrapped row's `u`
// must not be moved into the blank cell that the parser is about to write.
for (const [name, operation] of [['CUP', ''], ['ICH', '\x1b[@'], ['DCH', '\x1b[P']]) {
  test(`grown wrapped prefix ${name} keeps its writable columns separate from the suffix`, async t => {
    const term = terminal(t), input = 'abcdefghijklmnopqrstuvwxy';
    await write(term, input); term.resize(10, 6); term.resize(40, 6);
    await write(term, '\x1b[1;30H' + operation);
    assert.equal(term.buffer.normal.getLine(0).getCell(29).getWidth(), 1);
    assert.equal(term.buffer.normal.getLine(1).getCell(0).getChars(), 'u');
    await write(term, '!');
    assert.equal(text(term), input.slice(0, 20) + ' '.repeat(9) + '!' + input.slice(20));
    assert.equal(term.buffer.normal.getLine(0).getCell(29).getChars(), '!');
    assert.equal(term.buffer.normal.getLine(1).getCell(0).getChars(), 'u');
    validCellWidths(term);
  });
}

test('grown prefix edits are independent of printable and UTF-8 write boundaries', { timeout: 5000 }, async t => {
  const input = 'abcdefghijklmnopqrstuvwxy';
  for (const [column, output, expected] of [
    [30, '!中e\u0301?', input.slice(0, 20) + ' '.repeat(9) + '!中e\u0301?' + input.slice(20)],
    [20, '中!', input.slice(0, 19) + '中!' + input.slice(20)],
    [39, '!中', input.slice(0, 20) + ' '.repeat(18) + '!中wxy'],
    [30, '0123456789ABCDE', input.slice(0, 20) + ' '.repeat(9) + '0123456789ABCDEy'],
  ]) {
    for (const chunks of [[output], [...new TextEncoder().encode(output)].map(byte => Uint8Array.of(byte))]) {
      const term = terminal(t);
      await write(term, input); term.resize(10, 6); term.resize(40, 6);
      await write(term, `\x1b[1;${column}H`);
      for (const chunk of chunks) await write(term, chunk);
      assert.equal(text(term), expected, `column ${column}; ${chunks.length} writes`);
      validCellWidths(term);
    }
  }
});

test('edited grown prefix retains saved tail, marker and configured history on later reflow', async t => {
  const term = terminal(t), input = 'abcdefghijklmnopqrstuvwxy';
  await write(term, input + '\x1b7');
  const marker = term.registerMarker(0);
  t.after(() => marker.dispose());
  term.resize(10, 6); term.resize(40, 6);
  await write(term, '\x1b[1;30H!中');
  const edited = input.slice(0, 20) + ' '.repeat(9) + '!中' + input.slice(20);
  assert.equal(text(term), edited);
  for (const n of [10000, 20000, 5000]) term.options.scrollback = n;
  term.resize(13, 6); term.resize(40, 6);
  await write(term, '\x1b8?\r\n');
  assert.equal(text(term), edited + '?');
  assert.equal(term.buffer.normal.getLine(0).translateToString(true, 0, 40), edited + '?');
  assert.equal(marker.line, 0);
  assert.equal(term._core._bufferService.buffer.lines.maxLength, 5006);
  validCellWidths(term);
});
