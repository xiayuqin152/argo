import test from 'node:test';
import assert from 'node:assert/strict';
import { scanEdits, compactHistory } from '../../js/term-edits-model.js';

function terminalEdits(rows, engine, wrapped = []) {
  if (!['codex', 'claude'].includes(engine)) return [];
  return scanEdits(engine, 0, rows.length, i => ({ text: rows[i], wrapped: wrapped[i] })).edits;
}

const header = '• Edited src/start up.go (+1 -1)';
const rows = ['before', header, '     8  old', '     9 -before', '     9 +after', '    10  next', '', '• Ran tests'];
test('only numbered native edits fold, retaining filename, counts and boundaries', () => {
  assert.deepEqual(terminalEdits(rows, 'codex'), [{ start: 1, end: 6, name: 'src/start up.go', stats: '+1 −1' }]);
  for (const engine of ['claude', 'shell', undefined]) assert.deepEqual(terminalEdits(rows, engine), []);
  for (const input of [rows.slice(2), [header, '    1  hi', '    2  no change'], [header, '-example', '+example'], ['• Ran git diff', ...rows.slice(2)]]) {
    assert.deepEqual(terminalEdits(input, 'codex'), []);
  }
});
test('multi-file edit summaries keep one expandable row per file', () => {
  const edits = terminalEdits(['• Edited 2 files (+2 -1)', '  └ index.js (+1 -1)', '    1 -a', '    1 +b', '', '  └ app.js (+1 -0)', '    4  c', '    5 +d', '› prompt'], 'codex');
  assert.deepEqual(edits.map(({ start, end, name }) => [start, end, name]), [[1, 4, 'index.js'], [5, 8, 'app.js']]);
});
test('Claude native update stops before the next tool', () => {
  const edits = terminalEdits(['⏺ Update(README.md)', '  ⎿  Added 1 line, removed 1 line', '       12 - old', '       12 + new', '⏺ Bash(ls)'], 'claude');
  assert.deepEqual(edits, [{ start: 0, end: 4, name: 'README.md', stats: '2 行变更' }]);
});
test('scrollback fills the available space without moving subsequent rows', () => {
  const edits = terminalEdits(rows, 'codex');
  assert.deepEqual(compactHistory(edits, 4), {height: 2, lines: [0, edits[0]]});
  assert.deepEqual(compactHistory(edits, 0), {height: 6, lines: [0, edits[0]]});
  assert.equal(compactHistory(edits, 6), null);
  assert.equal(compactHistory([], 0), null);
});

test('fold single-line changes, consecutive files, gutters and resized rows', () => {
  const rows = ['• Added long/path-', 'file (+1 -0)', '    1 +first', '       continuation', 'more', '', '• Deleted another (+0 -1)', '    4 -last', '› prompt'];
  const edits = terminalEdits(rows, 'codex', [false, true, false, false, true]);
  assert.deepEqual(edits, [
    { start: 0, end: 5, name: 'long/path-file', stats: '+1 −0' },
    { start: 6, end: 8, name: 'another', stats: '+0 −1' },
  ]);
  assert.deepEqual(compactHistory(edits, 0, new Set([6])).lines, [edits[0], 5, edits[1], 7]);
  assert.deepEqual(compactHistory(edits, 2, new Set([6])).lines, [edits[0], 5, edits[1], 7]);
  assert.deepEqual(compactHistory(edits, 6, new Set([6])).lines, [edits[1], 7]);
});

test('Codex hunk gaps, rename and continuation preserve the next CLI line', () => {
  const lines = ['• Edited old → new (+2 -1)', '     1  context', '    10 -old', '    10 +new', '       ⋮', '    42 +last', '        long line', '    NOTE: a tool result'];
  assert.deepEqual(terminalEdits(lines, 'codex'), [{ start: 0, end: 7, name: 'old → new', stats: '+2 −1' }]);
  assert.deepEqual(terminalEdits([header, '    3  +literal in context'], 'codex'), []);
  assert.deepEqual(terminalEdits([header, '    3 +ignored'], 'codex', [true]), []);
});

test('an edit crossing into scrollback is identical at every checkpoint, including a wrapped file name', () => {
  for (const [engine, source] of [
    ['codex', ['• Edited new-', 'name.go (+2 -1)', '    1 -old', '    1 +new', '    2 +extra', 'after']],
    ['claude', ['⏺ Update(new-', 'name.go)', '  ⎿  Added 2 lines', '    1 +new', '    2 +extra', 'after']],
  ]) {
    const read = i => ({ text: source[i], wrapped: i === 1 });
    const full = scanEdits(engine, 0, source.length, read);
    for (let i = 1; i < source.length - 1; i++) {
      const { active } = scanEdits(engine, 0, i, read);
      assert.deepEqual(scanEdits(engine, i, source.length, read, active), full);
      assert.deepEqual(scanEdits(engine, i, source.length, read, active), full, 'checkpoint survives a repaint');
    }
    assert.equal(full.edits[0].name, 'new-name.go');
    assert.equal(full.active, null);
    const tail = scanEdits(engine, 0, source.length - 1, read).active;
    assert.deepEqual(scanEdits(engine, source.length - 1, source.length, read, tail).edits, [], 'completed above viewport');
  }
});
