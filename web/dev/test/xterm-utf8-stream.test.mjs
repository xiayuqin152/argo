import test from 'node:test';
import assert from 'node:assert/strict';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { Unicode11Addon } from '../../vendor/xterm/addon-unicode11.mjs';

const encoder = new TextEncoder();
async function parsed(parts) {
  const term = new Terminal({ cols: 120, rows: 2, allowProposedApi: true });
  try {
    term.loadAddon(new Unicode11Addon());
    term.unicode.activeVersion = '11';
    await new Promise(resolve => {
      parts.forEach((part, i) => term.write(part, i === parts.length - 1 ? resolve : undefined));
    });
    const line = term.buffer.normal.getLine(0);
    return { text: line.translateToString(true), cursor: term.buffer.normal.cursorX,
      cells: Array.from({ length: term.buffer.normal.cursorX }, (_, i) => {
        const cell = line.getCell(i); return [cell.getChars(), cell.getWidth()];
      }) };
  } finally { term.dispose(); }
}

test('UTF-8 zero-payload continuation bytes survive every split boundary', async () => {
  // 0x80 is a present continuation byte with a zero payload. Include CJK,
  // punctuation and four-byte characters with zeros at different positions.
  for (const text of ['总态思怀ABC', '性能优先，值而。', 'A𠀀😀B', 'A\u0400\u0800\u1000B']) {
    const bytes = encoder.encode(text), whole = await parsed([bytes]);
    assert.equal(whole.text, text);
    for (let split = 1; split < bytes.length; split++) {
      assert.deepEqual(await parsed([bytes.subarray(0, split), bytes.subarray(split)]), whole,
        `split ${split} of ${JSON.stringify(text)}`);
    }
  }
});

test('one-byte and two-byte writes retain CJK text, widths and following ASCII', async () => {
  const text = 'ASCII 总态思怀。𠀀😀 END', bytes = encoder.encode(text);
  const whole = await parsed([bytes]);
  for (const size of [1, 2]) {
    const parts = [];
    for (let i = 0; i < bytes.length; i += size) parts.push(bytes.subarray(i, i + size));
    assert.deepEqual(await parsed(parts), whole, `chunk size ${size}`);
  }
  assert.equal(whole.text, text);
  for (let i = 0; i < whole.cells.length; i++) {
    if (/\p{Script=Han}/u.test(whole.cells[i][0])) {
      assert.equal(whole.cells[i][1], 2);
      assert.deepEqual(whole.cells[i + 1], ['', 0]);
    }
  }
});

test('invalid overlong, surrogate and out-of-range UTF-8 stays rejected after split writes', async () => {
  for (const invalid of [[0xe0, 0x80, 0x80], [0xed, 0xa0, 0x80], [0xf4, 0x90, 0x80, 0x80]]) {
    const bytes = Uint8Array.from([...invalid, ...encoder.encode('OK')]);
    assert.equal((await parsed([bytes])).text, 'OK');
    assert.equal((await parsed([...bytes].map(byte => Uint8Array.of(byte)))).text, 'OK');
  }
});
