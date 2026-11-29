import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { Unicode11Addon } from '../../vendor/xterm/addon-unicode11.mjs';
import { extractText } from '../../js/termexport-model.js';

const input = 'abcdefghijklmnopqrstuvwxy', prefix = input.slice(0, 20);
const write = (term, data) => new Promise(resolve => term.write(data, resolve));
const text = term => extractText(term.buffer.active, term.cols);
function terminal(t, cols = 20, scrollback = 5000) {
  const term = new Terminal({ cols, rows: 6, scrollback, allowProposedApi: true });
  term.loadAddon(new Unicode11Addon()); term.unicode.activeVersion = '11';
  t.after(() => term.dispose());
  return term;
}
async function grown(t, n) {
  const term = terminal(t, 20, n);
  await write(term, input); term.resize(10, 6); term.resize(40, 6);
  return term;
}
const cell = (term, y, x) => term.buffer.active.getLine(y).getCell(x);
const cellData = c => [c.content, c.getChars(), c.getWidth(), c.fg, c.bg, c.extended.ext, c.extended.urlId];
function physical(term) {
  return Array.from({ length: 6 }, (_, y) => ({
    wrapped: term.buffer.active.getLine(y).isWrapped,
    cells: Array.from({ length: term.cols }, (_, x) => {
      return cellData(cell(term, y, x));
    }),
  }));
}

for (const [name, control] of [['CUP', ''], ['ICH', '\x1b[@'], ['DCH', '\x1b[P']]) {
  test(`wrapped prefix ${name}: new-column print preserves suffix`, async t => {
    const term = await grown(t);
    await write(term, '\x1b[1;30H' + control + '!');
    assert.equal(text(term), prefix + ' '.repeat(9) + '!uvwxy');
    assert.equal(cell(term, 0, 29).getChars(), '!');
    assert.equal(cell(term, 1, 0).getChars(), 'u');
    assert.equal(term.buffer.active.cursorX, 30);
    assert.equal(term.buffer.active.cursorY, 0);
  });
}

for (const split of [false, true]) {
  test(`physical prefix survives ${split ? 'split' : 'whole'} prints and controls`, async t => {
    for (const [column, output, expected] of [
      [30, '!?', prefix + ' '.repeat(9) + '!?uvwxy'],
      [19, 'ABCDEF', input.slice(0, 18) + 'ABCDEFuvwxy'],
      [30, 'ABCDEFGHIJKL', prefix + ' '.repeat(9) + 'ABCDEFGHIJKLvwxy'],
    ]) {
      const term = await grown(t);
      await write(term, `\x1b[1;${column}H`);
      for (const chunk of split ? [...output] : [output]) await write(term, chunk);
      assert.equal(text(term), expected);
    }
    const term = await grown(t);
    await write(term, '\x1b[1;30H!');
    await write(term, '\x1b[1;32H\x1b[@?');
    assert.equal(text(term), prefix + ' '.repeat(9) + '! ?uvwxy');
    assert.equal(cell(term, 1, 0).getChars(), 'u');
  });
}

// This oracle uses only native 40-column parsing, with the same physical rows.
// It has no pending rows/resize. Compare actual cells and cursor coordinates,
// including overwrite of the suffix when native wrap reaches its row.
for (const column of [39, 40]) for (const wrap of [true, false]) for (const insert of [false, true]) {
  for (const [label, output] of [['ASCII', '!?Z'], ['CJK', '中!'], ['combining', 'e\u0301!?']]) {
    for (const split of [false, true]) {
      test(`native cells col=${column} wrap=${wrap} IRM=${insert} ${label} split=${split}`, async t => {
        const term = await grown(t), native = terminal(t, 40);
        await write(native, prefix + '\x1b[40G uvwxy');
        const controls = `\x1b[1;${column}H\x1b[?7${wrap ? 'h' : 'l'}\x1b[4${insert ? 'h' : 'l'}\x1b[31m`;
        for (const target of [term, native]) {
          await write(target, controls);
          for (const chunk of split ? [...output] : [output]) await write(target, chunk);
        }
        assert.deepEqual(physical(term), physical(native));
        assert.deepEqual([term.buffer.active.cursorX, term.buffer.active.cursorY],
          [native.buffer.active.cursorX, native.buffer.active.cursorY]);
        assert.equal(text(term), text(native));
        // All wrapping cases reach the next physical row; export must retain
        // the traversed gap (except xterm's single wide-character wrap pad).
        if (wrap) {
          await write(term, '\r\n'); await write(native, '\r\n');
          assert.equal(text(term), text(native));
        }
      });
    }
  }
}

// Unicode11's combining marks join without widening. A provider fixture also
// exercises native width-changing joins (1 -> 2), including moving the joined
// glyph to the next row. This is parser coverage, not a new Unicode policy.
for (const column of [39, 40]) for (const split of [false, true]) {
  test(`native widening join col=${column} split=${split}`, async t => {
    const term = await grown(t), native = terminal(t, 40);
    await write(native, prefix + '\x1b[40G uvwxy');
    for (const target of [term, native]) {
      const provider = target._core._inputHandler._unicodeService._activeProvider;
      target.unicode.register({
        version: 'test-widening-join',
        wcwidth: code => provider.wcwidth(code),
        charProperties: (code, previous) => code === 0xfe0f && (previous >> 1 & 3) === 1
          ? (2 << 1) | 1 : provider.charProperties(code, previous),
      });
      target.unicode.activeVersion = 'test-widening-join';
      await write(target, `\x1b[1;${column}H\x1b[31m`);
      for (const chunk of split ? ['©', '\ufe0f', '!'] : ['©\ufe0f!']) await write(target, chunk);
    }
    assert.deepEqual(physical(term), physical(native));
    assert.equal(text(term), text(native));
    assert.deepEqual([term.buffer.active.cursorX, term.buffer.active.cursorY],
      [native.buffer.active.cursorX, native.buffer.active.cursorY]);
  });
}

test('multiple retained prefixes keep native overwrite across whole/split wraps', async t => {
  const body = 'abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWX';
  const output = '0123456789'.repeat(6);
  for (const split of [false, true]) {
    const term = terminal(t), native = terminal(t, 40);
    await write(term, body); term.resize(10, 6); term.resize(40, 6);
    await write(native, body.slice(0, 20) + '\x1b[40G ' + body.slice(20, 40) + '\x1b[40G ' + body.slice(40));
    await write(native, '\x1b[1;40H\x1b[X\x1b[2;40H\x1b[X');
    for (const target of [term, native]) {
      await write(target, '\x1b[1;19H');
      for (const chunk of split ? [...output] : [output]) await write(target, chunk);
    }
    assert.deepEqual(physical(term), physical(native));
    // Last edited prefix stops short of its edge, so its untouched capacity
    // padding is excluded from the logical text until actually traversed.
    assert.equal(text(term), body.slice(0, 18) + output + body.slice(40));
  }
});

for (const [label, sgr] of [
  ['background', '44'], ['inverse', '31;7'], ['underline', '31;4'],
  ['extended', '38;2;1;2;3;48;2;4;5;6;4:3;58:2::12:34:56'],
]) {
  test(`native pad preserves ${label} across write/UTF-8 chunks and SGR reset`, async t => {
    for (const reset of [false, true]) {
      const native = terminal(t, 40), tail = (reset ? '\x1b[0m' : '') + '!';
      // Seed the original physical rows using native controls and null cells.
      // The edge space is replaced by the native width-one, empty wrap pad.
      await write(native, prefix + '\x1b[40G uvwxy');
      await write(native, `\x1b[1;40H\x1b[${sgr}m中${tail}`);
      const expected = physical(native), pad = cellData(cell(native, 0, 39));
      assert.equal(pad[0], 1 << 22, 'native pad stays an empty width-one cell');
      assert.equal(pad[1], '');
      if (label === 'extended') assert.notEqual(pad[5], 0, 'exercise extended attributes');
      for (const chunks of [
        [`\x1b[${sgr}m中${tail}`],
        [`\x1b[${sgr}m中`, tail],
        [...Buffer.from(`\x1b[${sgr}m中${tail}`)].map(byte => Uint8Array.of(byte)),
      ]) {
        const term = await grown(t);
        await write(term, '\x1b[1;40H');
        for (const chunk of chunks) await write(term, chunk);
        assert.deepEqual(cellData(cell(term, 0, 39)), pad, 'split print changed the native wide-wrap pad attributes');
        assert.deepEqual(physical(term), expected);
        assert.equal(text(term), text(native));
        assert.deepEqual([term.buffer.active.cursorX, term.buffer.active.cursorY],
          [native.buffer.active.cursorX, native.buffer.active.cursorY]);
      }
    }
  });
}

test('pad attributes map only to a remaining wrap gap after a width change', async t => {
  for (const cols of [10, 20, 13, 80]) {
    const term = await grown(t), native = terminal(t, cols);
    // Native parser oracle at the target geometry: print the body as one run,
    // then erase just the addressed blank capacity cells back to real nulls.
    // ECH preserves wrap flags; do not turn empty cells into literal spaces.
    await write(native, prefix + ' '.repeat(19) + '\x1b[44;7;4:3;58:2::12:34:56m中!\x1b[0mxy');
    for (let offset = 20; offset < 39;) {
      const count = Math.min(cols - offset % cols, 39 - offset);
      await write(native, `\x1b[${Math.floor(offset / cols) + 1};${offset % cols + 1}H\x1b[${count}X`);
      offset += count;
    }
    const wraps = 39 % cols === cols - 1;
    const wideRow = Math.floor(39 / cols) + (wraps ? 1 : 0), wideCol = wraps ? 0 : 39 % cols;
    await write(native, `\x1b[${wideRow + 1};${wideCol + 4}H`);
    await write(term, '\x1b[1;40H\x1b[44;7;4:3;58:2::12:34:56m中');
    const pad = cellData(cell(term, 0, 39));
    term.resize(cols, 6);
    await write(term, '!');
    assert.deepEqual(physical(term), physical(native), `all native cells at cols=${cols}`);
    assert.equal(text(term), text(native), `native logical text at cols=${cols}`);
    assert.deepEqual([term.buffer.active.cursorX, term.buffer.active.cursorY],
      [native.buffer.active.cursorX, native.buffer.active.cursorY]);
    const gaps = [];
    for (let y = 0; y < term.buffer.normal.length; y++) for (let x = 0; x < cols; x++) {
      const c = cell(term, y, x);
      if (!c.getChars() && c.getWidth() === 1 && c.bg === pad[4]) gaps.push([x, y, cellData(c)]);
    }
    if (cols === 10 || cols === 20) assert.deepEqual(gaps, [[cols - 1, Math.floor(39 / cols), pad]]);
    else assert.deepEqual(gaps, [], 'old pad disappears when the wide cell fits');
  }
});

test('IRM in new blanks does not insert into the wrapped suffix', async t => {
  const term = await grown(t);
  await write(term, '\x1b[1;30H\x1b[4h!');
  await write(term, '?\x1b[4l');
  assert.equal(text(term), prefix + ' '.repeat(9) + '!?uvwxy');
  assert.equal(cell(term, 1, 0).getChars(), 'u');
});

test('native charset and REP keep their physical cell decisions', async t => {
  const term = await grown(t);
  await write(term, '\x1b[1;30H\x1b(0q\x1b[2b\x1b(B!');
  assert.equal(text(term), prefix + ' '.repeat(9) + '───!uvwxy');
  assert.equal(cell(term, 1, 0).getChars(), 'u');
});

test('saved prefix position survives later narrow/wide resize and LF mapping', async t => {
  const term = await grown(t);
  await write(term, '\x1b[1;30H!\x1b7');
  term.resize(7, 6); term.resize(50, 6);
  await write(term, '\x1b8?');
  assert.equal(text(term), prefix + ' '.repeat(9) + '!?uvwxy');
  await write(term, '\r\n\x1b8X');
  assert.equal(text(term), prefix + ' '.repeat(9) + '!X\nuvwxy');
});

test('LF maps live, saved and suffix marker together', async t => {
  const term = await grown(t), marker = term.registerMarker(0), native = terminal(t, 40);
  await write(native, prefix + ' '.repeat(20) + 'uvwxy');
  for (const target of [term, native]) await write(target, '\x1b[1;30H!\x1b7\r\n');
  // Native LF explicitly clears the destination's wrapped flag before flush.
  assert.equal(text(term), prefix + ' '.repeat(9) + '!\nuvwxy');
  assert.equal(text(term), text(native));
  assert.equal(marker.isDisposed, false); assert.equal(marker.line, 1);
  assert.deepEqual([term.buffer.active.cursorX, term.buffer.active.cursorY], [0, 1]);
  await write(term, '\x1b8?');
  await write(native, '\x1b8?');
  assert.equal(text(term), prefix + ' '.repeat(9) + '!?\nuvwxy');
  assert.equal(text(term), text(native));
});

for (const n of [5000, 10000, 20000]) {
  test(`retained prints are O(1) in history; marker/reading/capacity N=${n}`, async t => {
    const term = terminal(t, 20, n);
    await write(term, Array.from({ length: n + 10 }, (_, i) => `ROW${i}\r\n`).join('') + input);
    const marker = term.registerMarker(-10); term.scrollToLine(marker.line);
    const anchor = term.buffer.active.getLine(marker.line).translateToString(true);
    term.resize(10, 6); term.resize(40, 6);
    // Locate the retained prefix relative to the viewport after history trim.
    await write(term, `\x1b[${term.buffer.active.cursorY};30H`);
    const buffer = term._core._bufferService.buffer, get = buffer.lines.get;
    let reads = 0;
    buffer.lines.get = function (index) { reads++; return get.call(this, index); };
    try { await write(term, '!'); await write(term, '?'); }
    finally { buffer.lines.get = get; }
    assert.ok(reads < 100, `two retained prints read ${reads} rows at N=${n}`);
    assert.ok(text(term).endsWith(prefix + ' '.repeat(9) + '!?uvwxy'));
    await write(term, '\r\n');
    assert.equal(term.buffer.active.getLine(marker.line).translateToString(true), anchor);
    assert.equal(term.buffer.active.getLine(term.buffer.active.viewportY).translateToString(true), anchor);
    assert.equal(buffer.lines.maxLength, n + 6);
    assert.ok(buffer.lines.length <= n + 6);
    marker.dispose();
  });
}

test('full erase, alternate and reset retire or isolate pending physical rows', async t => {
  for (const action of ['erase', 'alternate', 'reset']) {
    const term = await grown(t);
    await write(term, '\x1b[1;30H!');
    if (action === 'erase') {
      await write(term, '\x1b[2J\x1b[HNEW');
      assert.equal(text(term), 'NEW');
    } else if (action === 'reset') {
      term.reset(); await write(term, 'NEW');
      assert.equal(text(term), 'NEW');
    } else {
      await write(term, '\x1b[?1049hALT'); term.resize(10, 6);
      assert.equal(term.buffer.active.type, 'alternate');
      assert.equal(term.buffer.active.length, 6);
      term.resize(40, 6); await write(term, '\x1b[?1049l?');
      assert.equal(text(term), prefix + ' '.repeat(9) + '!?uvwxy');
    }
  }
});

test('first Bash capture also survives UTF-8 byte-at-a-time parsing', async t => {
  const capture = JSON.parse(fs.readFileSync(new URL('./fixtures/stdout-resize-capture.json', import.meta.url)));
  const term = terminal(t, 27), at = capture.bash.raw.indexOf(capture.bash.redraw);
  for (const byte of Buffer.from(capture.bash.raw.slice(0, at))) await write(term, Uint8Array.of(byte));
  term.resize(13, 6);
  for (const byte of Buffer.from(capture.bash.raw.slice(at))) await write(term, Uint8Array.of(byte));
  term.resize(27, 6);
  assert.equal(text(term), 'p$ echo readline-ok\nreadline-ok\np$');
});
