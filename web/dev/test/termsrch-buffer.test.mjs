// Real xterm/parser/buffer behavior; no browser, DOM or child test wrappers.
import test from 'node:test';
import assert from 'node:assert/strict';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { Unicode11Addon } from '../../vendor/xterm/addon-unicode11.mjs';
import { findBufferMatches, snapshotBuffer, mapBufferMatches, makeMatcher, pickBufferMatch } from '../../js/termsrch-model.js';

const write = (term, text) => new Promise(resolve => term.write(text, resolve));
const coords = list => list.map(({ row, x, size, lineText }) => [row, x, size, lineText]);

test('buffer snapshots preserve terminal text and cell selections', async t => {
  await t.test('soft wraps join, hard breaks retain their context, blanks trim at logical ends', async () => {
    const term = new Terminal({ allowProposedApi: true, cols: 8, rows: 5, scrollback: 50 });
    try {
      await write(term, '  abcdefZ  \r\n\r\nnext\t \r\nend');
      const snapshot = snapshotBuffer(term);
      assert.equal(snapshot.text, '  abcdefZ\n\nnext\nend');
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('fZ'))), [[0, 7, 2, 'abcdefZ']]);
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('Z\\n\\nnext', { regex: true }))), [[1, 0, 20, 'abcdefZ']]);
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('\\n', { regex: true }))), [
        [2, 0, 1, 'abcdefZ'], [3, 0, 1, ''], [4, 0, 1, 'next'],
      ]);
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('Z\\n', { regex: true }))), [[1, 0, 2, 'abcdefZ']]);
      assert.deepEqual(mapBufferMatches(snapshot, [[0, 0], [snapshot.text.length, snapshot.text.length]]), []);
      assert.deepEqual(findBufferMatches(term, makeMatcher('(?:)', { regex: true })), []);
      assert.deepEqual(findBufferMatches(term, makeMatcher('')), []);
    } finally { term.dispose(); }
  });

  await t.test('emoji, wide tails and combining cells accept partial UTF-16 ranges', async () => {
    const term = new Terminal({ allowProposedApi: true, cols: 12, rows: 3 });
    try {
      term.loadAddon(new Unicode11Addon());
      term.unicode.activeVersion = '11';
      await write(term, 'A😀中e\u0301Z');
      const snapshot = snapshotBuffer(term);
      assert.equal(snapshot.text, 'A😀中e\u0301Z\n\n');
      assert.deepEqual(coords(mapBufferMatches(snapshot, [[1, 2], [2, 3], [3, 4], [5, 6], [1, 6]])), [
        [0, 1, 2, 'A😀中e\u0301Z'], [0, 1, 2, 'A😀中e\u0301Z'], [0, 3, 2, 'A😀中e\u0301Z'],
        [0, 5, 1, 'A😀中e\u0301Z'], [0, 1, 5, 'A😀中e\u0301Z'],
      ]);
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('Z'))), [[0, 6, 1, 'A😀中e\u0301Z']]);
      assert.deepEqual(coords(mapBufferMatches(snapshot, [[6, 7], [1, 3]])), [
        [0, 6, 1, 'A😀中e\u0301Z'], [0, 1, 2, 'A😀中e\u0301Z'],
      ], 'range order is caller order, including backwards endpoints');
    } finally { term.dispose(); }
  });

  await t.test('wide soft wraps omit only filler cells and preserve input spaces', async t => {
    const cases = [
      ['c中 across filler', 4, 'abc中Z', 'c中', 'abc中Z', 2, 4, 2],
      ['d中 across filler', 5, 'abcd中z', 'd中', 'abcd中z', 3, 4, 2],
      ['c 中 across an explicit last-column space', 4, 'abc 中Z', 'c 中', 'abc 中Z', 2, 4, 2],
      ['one actual space before filler', 4, 'ab 中Z', 'b 中', 'ab 中Z', 1, 5, 2],
      ['two actual spaces without filler', 4, 'ab  中Z', 'b  中', 'ab  中Z', 1, 5, 2],
      ['wide tail at the previous row edge', 5, 'abc中z', 'c中z', 'abc中z', 2, 4, 0],
      ['emoji across filler', 5, 'abcd😀z', 'd😀', 'abcd😀z', 3, 4, 2],
      ['combined wide cell across filler', 5, 'abcd中\u0301z', 'd中\u0301', 'abcd中\u0301z', 3, 4, 2],
    ];
    for (const [name, cols, input, query, context, x, size, endX] of cases) {
      await t.test(name, async () => {
        const term = new Terminal({ allowProposedApi: true, cols, rows: 3 });
        term.loadAddon(new Unicode11Addon()); term.unicode.activeVersion = '11';
        try {
          await write(term, input);
          assert.deepEqual(coords(findBufferMatches(term, makeMatcher(query))), [[0, x, size, context]]);
          const snapshot = snapshotBuffer(term);
          assert.equal(snapshot.text, context + '\n');
          const last = findBufferMatches(term, makeMatcher(input.at(-1)));
          assert.deepEqual(coords(last), [[1, endX, 1, context]]);
          const end = findBufferMatches(term, makeMatcher(input.at(-1) + '\\n', { regex: true }));
          assert.deepEqual(coords(end), [[1, endX, 2, context]]);
          if (query === 'd😀') {
            assert.deepEqual(coords(mapBufferMatches(snapshot, [[3, 5], [5, 6], [6, 7]])), [
              [0, 3, 4, context], [1, 0, 2, context], [1, 2, 1, context],
            ]);
          }
          if (query === 'd中\u0301') {
            assert.deepEqual(coords(mapBufferMatches(snapshot, [[5, 6]])), [[1, 0, 2, context]]);
          }
        } finally { term.dispose(); }
      });
    }
    await t.test('successive filler boundaries keep later offsets and order', async () => {
      const term = new Terminal({ allowProposedApi: true, cols: 5, rows: 4 });
      try {
        await write(term, 'abcd中ab中z');
        const snapshot = snapshotBuffer(term);
        assert.equal(snapshot.text, 'abcd中ab中z\n');
        assert.deepEqual(coords(mapBufferMatches(snapshot, [[3, 5], [6, 8], [8, 9]])), [
          [0, 3, 4, 'abcd中ab中z'], [1, 3, 4, 'abcd中ab中z'], [2, 2, 1, 'abcd中ab中z'],
        ]);
      } finally { term.dispose(); }
    });
    await t.test('hard breaks after a filler keep newline selections and context', async () => {
      const term = new Terminal({ allowProposedApi: true, cols: 5, rows: 4 });
      try {
        await write(term, 'abcd中z\r\n后');
        assert.equal(snapshotBuffer(term).text, 'abcd中z\n后\n');
        assert.deepEqual(coords(findBufferMatches(term, makeMatcher('d中z\\n后', { regex: true }))), [[0, 3, 9, 'abcd中z']]);
        assert.deepEqual(coords(findBufferMatches(term, makeMatcher('\\n后', { regex: true }))), [[2, 0, 2, 'abcd中z']]);
      } finally { term.dispose(); }
    });
  });

  await t.test('repeated contexts keep top-to-bottom ordinals', async () => {
    const term = new Terminal({ allowProposedApi: true, cols: 12, rows: 4 });
    try {
      await write(term, ' hit hit\r\nhit\r\n hit hit');
      const list = findBufferMatches(term, makeMatcher('hit'));
      assert.deepEqual(coords(list), [
        [0, 1, 3, 'hit hit'], [0, 5, 3, 'hit hit'], [1, 0, 3, 'hit'],
        [2, 1, 3, 'hit hit'], [2, 5, 3, 'hit hit'],
      ]);
      assert.equal(pickBufferMatch(list, { occurrence: 4, text: 'hit hit' }), list[4]);
      assert.equal(pickBufferMatch(list, { occurrence: 1, text: 'hit' }), list[2]);
    } finally { term.dispose(); }
  });

  await t.test('new output and reveal resize/reflow use new snapshots', async () => {
    const term = new Terminal({ allowProposedApi: true, cols: 8, rows: 3, scrollback: 10 });
    try {
      await write(term, 'abcdefNEEDLE\r\n');
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('NEEDLE'))), [[0, 6, 6, 'abcdefNEEDLE']]);
      term.resize(4, 3);
      const narrow = snapshotBuffer(term);
      assert.deepEqual(coords(mapBufferMatches(narrow, makeMatcher('NEEDLE')(narrow.text))), [[1, 2, 6, 'abcdefNEEDLE']]);
      await write(term, 'NEEDLE\r\n');
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('NEEDLE'))), [
        [1, 2, 6, 'abcdefNEEDLE'], [3, 0, 6, 'NEEDLE'],
      ]);
      term.resize(12, 3);
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('NEEDLE'))), [
        [0, 6, 6, 'abcdefNEEDLE'], [1, 0, 6, 'NEEDLE'],
      ]);
    } finally { term.dispose(); }
  });

  await t.test('empty and absent buffers and invalid matchers have no selections', () => {
    assert.deepEqual(mapBufferMatches(snapshotBuffer(null), [[0, 1]]), []);
    assert.deepEqual(findBufferMatches(null, makeMatcher('x')), []);
    assert.deepEqual(findBufferMatches({}, null), []);
  });
});

test('buffer snapshots keep the available wrapped head', async t => {
  await t.test('clear retains the visible last fragment as the first logical line', async () => {
    const term = new Terminal({ allowProposedApi: true, cols: 8, rows: 4, scrollback: 20000 });
    try {
      await write(term, 'a'.repeat(32) + '!');
      term.clear();
      assert.equal(term.buffer.active.getLine(0).isWrapped, true);
      assert.equal(term.buffer.active.getLine(0).translateToString(true), '!');
      assert.equal(snapshotBuffer(term).text, '!\n\n\n');
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('!'))), [[0, 0, 1, '!']]);
      assert.deepEqual(findBufferMatches(term, makeMatcher('a')), []);
    } finally { term.dispose(); }
  });

  await t.test('natural retention trim keeps remaining wraps and the next hard line', async () => {
    // The small fixture forces real buffer retention without changing settings.
    const term = new Terminal({ allowProposedApi: true, cols: 8, rows: 3, scrollback: 1 });
    try {
      await write(term, 'prefix--abcdefghijklmnopqrstuvwxTAIL!');
      assert.equal(term.buffer.active.length, 4);
      assert.equal(term.buffer.active.getLine(0).isWrapped, true);
      assert.equal(term.buffer.active.getLine(0).translateToString(true), 'abcdefgh');
      assert.equal(snapshotBuffer(term).text, 'abcdefghijklmnopqrstuvwxTAIL!');
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('ghij'))), [[0, 6, 4, 'abcdefghijklmnopqrstuvwxTAIL!']]);
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('TAIL!'))), [[3, 0, 5, 'abcdefghijklmnopqrstuvwxTAIL!']]);
      assert.deepEqual(findBufferMatches(term, makeMatcher('prefix--')), []);

      await write(term, '\r\nnext');
      assert.equal(term.buffer.active.length, 4);
      assert.equal(term.buffer.active.getLine(0).isWrapped, true);
      assert.equal(term.buffer.active.getLine(0).translateToString(true), 'ijklmnop');
      assert.equal(snapshotBuffer(term).text, 'ijklmnopqrstuvwxTAIL!\nnext');
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('ij'))), [[0, 0, 2, 'ijklmnopqrstuvwxTAIL!']]);
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('!\\nnext', { regex: true }))), [[2, 4, 8, 'ijklmnopqrstuvwxTAIL!']]);
      assert.deepEqual(findBufferMatches(term, makeMatcher('ghij')), []);
    } finally { term.dispose(); }
  });

  await t.test('orphan head preserves Unicode, typed spaces, filler, breaks and ordinals', async () => {
    const term = new Terminal({ allowProposedApi: true, cols: 8, rows: 4, scrollback: 5000 });
    term.loadAddon(new Unicode11Addon()); term.unicode.activeVersion = '11';
    try {
      await write(term, 'a'.repeat(32) + '!');
      term.clear();
      await write(term, ' abcde中😀e\u0301 Z  \r\n\r\nhit hit\r\nhit hit');
      const head = term.buffer.active.getLine(0);
      assert.equal(head.isWrapped, true);
      assert.equal(head.getCell(7).getCode(), 0);
      assert.equal(head.getCell(7).getWidth(), 1);
      assert.equal(term.buffer.active.getLine(1).getCell(0).getWidth(), 2);
      const context = '! abcde中😀e\u0301 Z';
      const snapshot = snapshotBuffer(term);
      assert.equal(snapshot.text, context + '\n\nhit hit\nhit hit');
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('! abc'))), [[0, 0, 5, context]]);
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('e中'))), [[0, 6, 4, context]]);
      assert.deepEqual(findBufferMatches(term, makeMatcher('e 中')), []);
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('中😀e\u0301'))), [[1, 0, 5, context]]);
      assert.deepEqual(coords(mapBufferMatches(snapshot, [[8, 9], [9, 10], [11, 12]])), [
        [1, 2, 2, context], [1, 2, 2, context], [1, 4, 1, context],
      ]);
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('Z\\n', { regex: true }))), [[1, 6, 2, context]]);
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('Z\\n\\nhit', { regex: true }))), [[1, 6, 21, context]]);
      assert.deepEqual(coords(findBufferMatches(term, makeMatcher('\\nhit', { regex: true }))), [
        [4, 0, 3, ''], [5, 0, 3, 'hit hit'],
      ]);
      const matches = findBufferMatches(term, makeMatcher('hit'));
      assert.deepEqual(coords(matches), [
        [4, 0, 3, 'hit hit'], [4, 4, 3, 'hit hit'], [5, 0, 3, 'hit hit'], [5, 4, 3, 'hit hit'],
      ]);
      assert.equal(pickBufferMatch(matches, { occurrence: 3, text: 'hit hit' }), matches[3]);
      assert.deepEqual(findBufferMatches(term, makeMatcher('(?:)', { regex: true })), []);
    } finally { term.dispose(); }
  });
});
