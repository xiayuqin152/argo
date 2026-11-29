// Plain-text extraction for 复制全部输出 / 保存输出为文件 (docs/api.md v1.41).
import test from 'node:test';
import assert from 'node:assert/strict';
import { lineText, logicalLines, extractText, exportSnapshot, exportLineCount, exportFilename, MAX_EXPORT_LINES, bufferCut, cutNote, withCutNote, prevOutputTail } from '../../js/termexport-model.js';
import fs from 'node:fs';
import vm from 'node:vm';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { Unicode11Addon } from '../../vendor/xterm/addon-unicode11.mjs';

const cell = (chars, width = 1) => ({ getChars: () => chars, getWidth: () => width });
const blank = () => cell(' ', 1);

// cells: array of cell objects; a row is {cells, isWrapped}
const row = (cells, isWrapped = false) => ({ isWrapped, getCell: (x) => cells[x] });
const buffer = (rows) => ({ length: rows.length, getLine: (y) => rows[y] });

// Text → xterm cells: a CJK/wide grapheme is a lead cell plus a zero-width
// continuation, exactly what xterm stores.
function rowsOf(text, { cols = 20, wraps = [] } = {}) {
  return String(text).split('\n').map((line, i) => {
    const cells = [];
    for (const ch of line) {
      const wide = /[ᄀ-ᅟ⺀-꓏가-힣豈-﫿︰-﹏＀-｠￠-￦]/u.test(ch);
      cells.push(cell(ch, wide ? 2 : 1));
      if (wide) cells.push(cell('', 0));
    }
    return row(cells, wraps.includes(i));
  });
}

test('wide characters keep their grapheme and drop the continuation cell', () => {
  const lines = rowsOf('中文a');
  assert.equal(lineText(lines[0], 5), '中文a');
  assert.equal(extractText(buffer(lines), 20), '中文a');
});

test('a wrapped physical row joins its continuation without a line break', () => {
  // Two full-width physical rows, the second marked isWrapped: one logical line.
  const lines = rowsOf('AAAA\nBBBB', { cols: 4, wraps: [1] });
  assert.deepEqual(logicalLines(buffer(lines), 4), ['AAAABBBB']);
  assert.equal(extractText(buffer(lines), 4), 'AAAABBBB');
});

test('trailing spaces and tabs are removed per logical line, breaks preserved', () => {
  const text = 'one   \ntwo\t\t\nthree';
  assert.equal(extractText(buffer(rowsOf(text)), 20), 'one\ntwo\nthree');
});

test('a wrapped line trims only at its logical end', () => {
  const lines = [row([cell('a'), cell(' ')], false), row([cell('b'), cell(' ')], true), row([cell('c')], false)];
  assert.deepEqual(logicalLines(buffer(lines), 2), ['a b', 'c']);
  assert.equal(extractText(buffer(lines), 2), 'a b\nc');
});

test('trailing blank screen rows do not add newlines', () => {
  const lines = rowsOf('kept\n\n');
  assert.deepEqual(logicalLines(buffer(lines), 20), ['kept', '', '']);
  assert.equal(exportLineCount(buffer(lines), 20), 3);
  assert.equal(extractText(buffer(lines), 20), 'kept');
});

test('empty and malformed buffers are empty, never throw', () => {
  assert.equal(extractText(buffer([]), 20), '');
  assert.equal(extractText(null, 20), '');
  assert.equal(extractText(buffer(rowsOf('x')), 0), '');
  assert.equal(extractText({ length: 1 }, 20), '');
  assert.equal(lineText(null, 20), '');
});

test('snapshot preserves untrimmed counts for blank, wrapped and invalid buffers', () => {
  for (const [active, cols, expected] of [
    [buffer(rowsOf('kept\n\n')), 20, { text: 'kept', lines: 3 }],
    [buffer(rowsOf('\n\n')), 20, { text: '', lines: 3 }],
    [buffer(rowsOf('AAAA\nBBBB\n', { wraps: [1] })), 4, { text: 'AAAABBBB', lines: 2 }],
    [buffer([]), 20, { text: '', lines: 0 }],
    [null, 20, { text: '', lines: 0 }],
    [{ length: 1 }, 20, { text: '', lines: 0 }],
    [buffer(rowsOf('x')), 0, { text: '', lines: 0 }],
  ]) assert.deepEqual(exportSnapshot(active, cols), expected);
});

test('snapshot preserves real normal, alternate, CJK padding and deferred spans', async t => {
  const term = new Terminal({ cols: 20, rows: 6, scrollback: 5000, allowProposedApi: true });
  term.loadAddon(new Unicode11Addon()); term.unicode.activeVersion = '11';
  t.after(() => term.dispose());
  const write = data => new Promise(resolve => term.write(data, resolve));
  const check = (text, lines) => {
    const active = term.buffer.active;
    assert.deepEqual(exportSnapshot(active, term.cols), { text, lines });
    assert.equal(extractText(active, term.cols), text);
    assert.equal(exportLineCount(active, term.cols), lines);
  };
  const input = 'abcdefghijklmnopqrstuvwxy';
  await write(input);
  check(input, 5);
  term.resize(10, 6);
  check(input, 5);
  term.resize(40, 6);
  check(input, 5);
  await write('\x1b[1;30H!');
  check(input.slice(0, 20) + ' '.repeat(9) + '!uvwxy', 5);
  await write('\x1b[?1049h\x1b[H');
  await write('ALT\r\n' + 'a'.repeat(39) + '中');
  check('ALT\n' + 'a'.repeat(39) + '中', 5);
  await write('\x1b[?1049l');
  check(input.slice(0, 20) + ' '.repeat(9) + '!uvwxy', 5);
  await write('\x1b[2J\x1b[H' + 'a'.repeat(39) + '中');
  check('a'.repeat(39) + '中', 5);
});

test('paneOutput reads a 5000 by 160 buffer only once per export', () => {
  const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
  const paneOutput = vm.runInNewContext('(' + source.match(/function paneOutput\(pane\) \{[\s\S]*?\n\}/u)[0] + ')', { exportSnapshot, bufferCut });
  let reads = 0;
  const full = { length: 160, isWrapped: false, getCell: () => { reads++; return cell('x'); } };
  const active = { type: 'normal', length: 5000, getLine: index => index < 5000 ? full : undefined };
  const pane = { term: { buffer: { active }, cols: 160, rows: 24, options: { scrollback: 5000 } } };
  const legacy = { text: extractText(active, 160), lines: exportLineCount(active, 160) };
  assert.equal(reads, 1610000);
  reads = 0;
  const out = paneOutput(pane);
  assert.equal(out.text, legacy.text);
  assert.equal(out.lines, legacy.lines);
  assert.equal(out.alternate, false);
  assert.equal(out.cut, false);
  assert.equal(reads, 805000);
  reads = 0;
  full.getCell = () => { reads++; return blank(); };
  const blankOut = paneOutput(pane);
  assert.equal(blankOut.text, '');
  assert.equal(blankOut.lines, 5000);
  assert.equal(reads, 805000);
  assert.equal(paneOutput(null), null);
});

// FT60-06: xterm keeps at most 20000 + rows lines (TM-10), so 100000 could
// never ask; the question comes at 10000.
test('the confirm threshold is reachable with the largest scrollback', () => {
  assert.equal(MAX_EXPORT_LINES, 10000);
  assert.ok(MAX_EXPORT_LINES < 20000);
});

// FT60-06: a full buffer has dropped its oldest lines: say so.
test('a full buffer counts as cut; the note says how many lines are left', () => {
  assert.equal(bufferCut({ type: 'normal', length: 5030 }, 30, 5000), true);
  assert.equal(bufferCut({ type: 'normal', length: 5029 }, 30, 5000), false);
  assert.equal(bufferCut({ type: 'alternate', length: 30 }, 30, 0), false, 'the alternate screen says its own thing');
  assert.equal(cutNote(5021), '仅含最近 5021 行，更早的已不在终端里');
  assert.equal(withCutNote('a\nb', 2), '[仅含最近 2 行，更早的已不在终端里]\na\nb');
});

test('file name: title + timestamp, filesystem-hostile characters replaced', () => {
  const now = new Date(2026, 10, 2, 19, 5, 7);
  assert.equal(exportFilename('Claude', now), 'Claude-20261102-190507.txt');
  assert.equal(exportFilename('a/b:c*?"<>| d', now), 'a-b-c- d-20261102-190507.txt');
  assert.equal(exportFilename('', now), 'terminal-20261102-190507.txt');
  assert.equal(exportFilename('x'.repeat(200), now).length, 80 + 1 + 15 + 4);
});

// FT110-02: the 「上次输出」 block above a shell reopened in place keeps the
// last lines of the old buffer; a cut is said, never silent.
test('prevOutputTail keeps the last lines and says when it cut', () => {
  assert.deepEqual(prevOutputTail('a\nb\nc', 5), { text: 'a\nb\nc', cut: 0 });
  assert.deepEqual(prevOutputTail('a\nb\nc', 2), { text: 'b\nc', cut: 1 });
  assert.deepEqual(prevOutputTail('', 2), { text: '', cut: 0 });
  // CJK and wide lines are kept whole.
  assert.deepEqual(prevOutputTail('一\n二三\n四', 2), { text: '二三\n四', cut: 1 });
});
